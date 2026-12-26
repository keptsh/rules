// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 kept contributors

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Action is what happens on a transition or on entering a state.
// v0.1 supports one type: "webhook" (HTTP POST of a JSON event).
type Action struct {
	Type    string          `json:"type"`
	URL     string          `json:"url"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// Transition moves to NextState when Condition is true for an input.
type Transition struct {
	Condition string   `json:"condition"`
	NextState string   `json:"next_state"`
	Actions   []Action `json:"actions,omitempty"`
	expr      Expr
}

// State is one node of a detector model.
type State struct {
	Name        string       `json:"name"`
	OnEnter     []Action     `json:"on_enter,omitempty"`
	Transitions []Transition `json:"transitions,omitempty"`
}

// Model is a detector model: a state machine fed by one named input.
// When Key is set (a field path), each distinct value of that field gets its
// own detector instance, e.g. one per device id.
type Model struct {
	Name         string    `json:"name"`
	Description  string    `json:"description,omitempty"`
	Input        string    `json:"input"`
	Key          string    `json:"key,omitempty"`
	InitialState string    `json:"initial_state"`
	States       []State   `json:"states"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (m *Model) state(name string) *State {
	for i := range m.States {
		if m.States[i].Name == name {
			return &m.States[i]
		}
	}
	return nil
}

func validAction(a Action) error {
	if a.Type != "webhook" {
		return fmt.Errorf("unsupported action type %q (only \"webhook\")", a.Type)
	}
	u, err := url.Parse(a.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("webhook url must be an http(s) URL")
	}
	return nil
}

// Compile validates the model and compiles its conditions.
func (m *Model) Compile() error {
	if !nameRE.MatchString(m.Name) {
		return fmt.Errorf("name must match [A-Za-z0-9._-]{1,128}")
	}
	if !nameRE.MatchString(m.Input) {
		return fmt.Errorf("input must match [A-Za-z0-9._-]{1,128}")
	}
	if len(m.States) == 0 {
		return fmt.Errorf("at least one state is required")
	}
	seen := map[string]bool{}
	for _, s := range m.States {
		if !nameRE.MatchString(s.Name) {
			return fmt.Errorf("state name %q must match [A-Za-z0-9._-]{1,128}", s.Name)
		}
		if seen[s.Name] {
			return fmt.Errorf("duplicate state %q", s.Name)
		}
		seen[s.Name] = true
	}
	if m.InitialState == "" {
		m.InitialState = m.States[0].Name
	}
	if !seen[m.InitialState] {
		return fmt.Errorf("initial_state %q is not a state", m.InitialState)
	}
	for si := range m.States {
		s := &m.States[si]
		for _, a := range s.OnEnter {
			if err := validAction(a); err != nil {
				return fmt.Errorf("state %q on_enter: %v", s.Name, err)
			}
		}
		for ti := range s.Transitions {
			t := &s.Transitions[ti]
			if !seen[t.NextState] {
				return fmt.Errorf("state %q transition %d: next_state %q is not a state", s.Name, ti, t.NextState)
			}
			e, err := Compile(t.Condition)
			if err != nil {
				return fmt.Errorf("state %q transition %d: condition: %v", s.Name, ti, err)
			}
			t.expr = e
			for _, a := range t.Actions {
				if err := validAction(a); err != nil {
					return fmt.Errorf("state %q transition %d: %v", s.Name, ti, err)
				}
			}
		}
	}
	return nil
}

// Detector is one running instance of a model.
type Detector struct {
	Model     string          `json:"model"`
	Key       string          `json:"key"`
	State     string          `json:"state"`
	LastInput json.RawMessage `json:"last_input,omitempty"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type state struct {
	Models    map[string]*Model               `json:"models"`
	Detectors map[string]map[string]*Detector `json:"detectors"`
}

// Server holds detector models and detector instances.
type Server struct {
	cfg    Config
	mu     sync.Mutex
	st     state
	path   string
	client *http.Client
	hooks  sync.WaitGroup
}

// NewServer loads saved state from cfg.DataDir.
func NewServer(cfg Config) (*Server, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	s := &Server{
		cfg:    cfg,
		path:   filepath.Join(cfg.DataDir, "rules.json"),
		client: &http.Client{Timeout: 10 * time.Second},
	}
	b, err := os.ReadFile(s.path)
	if err == nil {
		if err := json.Unmarshal(b, &s.st); err != nil {
			return nil, fmt.Errorf("reading %s: %w", s.path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if s.st.Models == nil {
		s.st.Models = map[string]*Model{}
	}
	if s.st.Detectors == nil {
		s.st.Detectors = map[string]map[string]*Detector{}
	}
	for name, m := range s.st.Models {
		if err := m.Compile(); err != nil {
			return nil, fmt.Errorf("saved model %q: %v", name, err)
		}
	}
	return s, nil
}

func (s *Server) save() error {
	b, err := json.MarshalIndent(&s.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Handler returns the HTTP handler with auth applied.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": serviceName, "version": version})
	})
	mux.HandleFunc("GET /detector-models", s.listModels)
	mux.HandleFunc("POST /detector-models", s.createModel)
	mux.HandleFunc("GET /detector-models/{name}", s.getModel)
	mux.HandleFunc("PUT /detector-models/{name}", s.putModel)
	mux.HandleFunc("DELETE /detector-models/{name}", s.deleteModel)
	mux.HandleFunc("GET /detector-models/{name}/detectors", s.listDetectors)
	mux.HandleFunc("DELETE /detector-models/{name}/detectors/{key}", s.resetDetector)
	mux.HandleFunc("POST /inputs/{name}", s.postInput)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	return requireKey(s.cfg.APIKey, mux)
}

func decodeModel(r *http.Request) (*Model, error) {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	var m Model
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("invalid JSON body: %v", err)
	}
	return &m, nil
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Model, 0, len(s.st.Models))
	for _, m := range s.st.Models {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"detector_models": out})
}

func (s *Server) createModel(w http.ResponseWriter, r *http.Request) {
	m, err := decodeModel(r)
	if err == nil {
		err = m.Compile()
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.st.Models[m.Name]; ok {
		writeError(w, http.StatusConflict, "detector model already exists")
		return
	}
	now := time.Now().UTC()
	m.CreatedAt, m.UpdatedAt = now, now
	s.st.Models[m.Name] = m
	if err := s.save(); err != nil {
		writeError(w, http.StatusInternalServerError, "saving: "+err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

func (s *Server) getModel(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.st.Models[r.PathValue("name")]
	if !ok {
		writeError(w, http.StatusNotFound, "detector model not found")
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) putModel(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	m, err := decodeModel(r)
	if err == nil && m.Name != "" && m.Name != name {
		err = fmt.Errorf("name in body does not match path")
	}
	if err == nil {
		m.Name = name
		err = m.Compile()
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	status := http.StatusOK
	if old, ok := s.st.Models[name]; ok {
		m.CreatedAt = old.CreatedAt
		// Detectors sitting in a state that no longer exists start over.
		for _, d := range s.st.Detectors[name] {
			if m.state(d.State) == nil {
				d.State, d.UpdatedAt = m.InitialState, now
			}
		}
	} else {
		m.CreatedAt = now
		status = http.StatusCreated
	}
	m.UpdatedAt = now
	s.st.Models[name] = m
	if err := s.save(); err != nil {
		writeError(w, http.StatusInternalServerError, "saving: "+err.Error())
		return
	}
	writeJSON(w, status, m)
}

func (s *Server) deleteModel(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.st.Models[name]; !ok {
		writeError(w, http.StatusNotFound, "detector model not found")
		return
	}
	delete(s.st.Models, name)
	delete(s.st.Detectors, name)
	if err := s.save(); err != nil {
		writeError(w, http.StatusInternalServerError, "saving: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listDetectors(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.st.Models[name]; !ok {
		writeError(w, http.StatusNotFound, "detector model not found")
		return
	}
	out := []*Detector{}
	for _, d := range s.st.Detectors[name] {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	writeJSON(w, http.StatusOK, map[string]any{"detectors": out})
}

func (s *Server) resetDetector(w http.ResponseWriter, r *http.Request) {
	name, key := r.PathValue("name"), r.PathValue("key")
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.st.Detectors[name][key]; !ok {
		writeError(w, http.StatusNotFound, "detector not found")
		return
	}
	delete(s.st.Detectors[name], key)
	if err := s.save(); err != nil {
		writeError(w, http.StatusInternalServerError, "saving: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Outcome reports what one detector did with an input.
type Outcome struct {
	Model        string `json:"detector_model"`
	Key          string `json:"key"`
	From         string `json:"from,omitempty"`
	To           string `json:"to"`
	Created      bool   `json:"created,omitempty"`
	Transitioned bool   `json:"transitioned"`
	ActionsFired int    `json:"actions_fired"`
	Skipped      string `json:"skipped,omitempty"`
}

type event struct {
	url  string
	body []byte
}

func keyString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, x != ""
	case float64:
		b, _ := json.Marshal(x)
		return string(b), true
	case bool:
		return fmt.Sprint(x), true
	}
	return "", false
}

func (s *Server) postInput(w http.ResponseWriter, r *http.Request) {
	input := r.PathValue("name")
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "reading body: "+err.Error())
		return
	}
	var data any
	if err := json.Unmarshal(raw, &data); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if _, ok := data.(map[string]any); !ok {
		writeError(w, http.StatusBadRequest, "input must be a JSON object")
		return
	}
	compact := new(bytes.Buffer)
	_ = json.Compact(compact, raw)

	s.mu.Lock()
	names := []string{}
	for n, m := range s.st.Models {
		if m.Input == input {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	now := time.Now().UTC()
	outcomes := []Outcome{}
	var events []event
	for _, n := range names {
		m := s.st.Models[n]
		key := "default"
		if m.Key != "" {
			k, ok := keyString(Lookup(data, strings.Split(m.Key, ".")))
			if !ok {
				outcomes = append(outcomes, Outcome{Model: n, Skipped: "key field " + m.Key + " missing or not a scalar"})
				continue
			}
			key = k
		}
		if s.st.Detectors[n] == nil {
			s.st.Detectors[n] = map[string]*Detector{}
		}
		d, ok := s.st.Detectors[n][key]
		o := Outcome{Model: n, Key: key}
		add := func(evs []event) {
			events = append(events, evs...)
			o.ActionsFired += len(evs)
		}
		if !ok {
			d = &Detector{Model: n, Key: key, State: m.InitialState}
			s.st.Detectors[n][key] = d
			o.Created = true
			add(s.fire(m.state(d.State).OnEnter, m, key, "enter", "", d.State, data, now))
		}
		o.From = d.State
		for _, t := range m.state(d.State).Transitions {
			if truthy(t.expr.Eval(data)) {
				o.Transitioned = true
				add(s.fire(t.Actions, m, key, "transition", d.State, t.NextState, data, now))
				add(s.fire(m.state(t.NextState).OnEnter, m, key, "enter", d.State, t.NextState, data, now))
				d.State = t.NextState
				break
			}
		}
		o.To = d.State
		d.LastInput = json.RawMessage(compact.Bytes())
		d.UpdatedAt = now
		outcomes = append(outcomes, o)
	}
	var saveErr error
	if len(names) > 0 {
		saveErr = s.save()
	}
	s.mu.Unlock()
	if saveErr != nil {
		writeError(w, http.StatusInternalServerError, "saving: "+saveErr.Error())
		return
	}
	for _, e := range events {
		s.post(e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"input": input, "results": outcomes})
}

// webhookEvent is the JSON body sent to webhook actions. "text" and
// "content" make it readable when pointed at Slack or Discord webhooks.
type webhookEvent struct {
	DetectorModel string          `json:"detector_model"`
	Key           string          `json:"key"`
	Event         string          `json:"event"`
	From          string          `json:"from,omitempty"`
	To            string          `json:"to"`
	Input         any             `json:"input"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	Timestamp     time.Time       `json:"timestamp"`
	Text          string          `json:"text"`
	Content       string          `json:"content"`
}

func (s *Server) fire(actions []Action, m *Model, key, kind, from, to string, input any, now time.Time) []event {
	var out []event
	for _, a := range actions {
		msg := fmt.Sprintf("kept/rules %s[%s]: %s -> %s", m.Name, key, from, to)
		if kind == "enter" && from == "" {
			msg = fmt.Sprintf("kept/rules %s[%s]: started in %s", m.Name, key, to)
		}
		b, _ := json.Marshal(webhookEvent{
			DetectorModel: m.Name, Key: key, Event: kind, From: from, To: to,
			Input: input, Payload: a.Payload, Timestamp: now, Text: msg, Content: msg,
		})
		out = append(out, event{url: a.URL, body: b})
	}
	return out
}

func (s *Server) post(e event) {
	s.hooks.Add(1)
	go func() {
		defer s.hooks.Done()
		resp, err := s.client.Post(e.url, "application/json", bytes.NewReader(e.body))
		if err != nil {
			log.Printf("rules: webhook failed: %v", err)
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			log.Printf("rules: webhook returned %s", resp.Status)
		}
	}()
}
