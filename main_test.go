// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 kept contributors

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T, cfg Config) (*Server, *httptest.Server) {
	t.Helper()
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func do(t *testing.T, method, url, body string, hdr ...string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(b) > 0 {
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("%s %s: non-JSON response %q", method, url, b)
		}
	}
	return resp.StatusCode, out
}

func TestExpressions(t *testing.T) {
	input := map[string]any{}
	_ = json.Unmarshal([]byte(`{
		"temp": 31.5, "status": "on", "armed": false, "name": "",
		"device": {"id": "d1", "zone": {"floor": 2}},
		"sensors": [{"ok": true}, {"ok": false}]
	}`), &input)
	cases := []struct {
		src  string
		want bool
	}{
		{`temp > 30`, true},
		{`temp < 30`, false},
		{`temp >= 31.5 && temp <= 31.5`, true},
		{`temp > -5`, true},
		{`status == "on"`, true},
		{`status != 'on'`, false},
		{`status == "off" || temp > 31`, true},
		{`!armed`, true},
		{`!(armed || status == "on")`, false},
		{`device.zone.floor == 2`, true},
		{`device.id == "d1" && device.zone.floor > 1`, true},
		{`sensors.0.ok == true && sensors.1.ok == false`, true},
		{`sensors.5.ok == null`, true},
		{`missing == null`, true},
		{`missing > 3`, false},
		{`status > 3`, false},
		{`name`, false},
		{`temp`, true},
		{`"b" > "a"`, true},
		{`1e2 == 100`, true},
		{`true && (false || 1 == 1)`, true},
	}
	for _, c := range cases {
		e, err := Compile(c.src)
		if err != nil {
			t.Errorf("Compile(%q): %v", c.src, err)
			continue
		}
		if got := truthy(e.Eval(input)); got != c.want {
			t.Errorf("%q = %v, want %v", c.src, got, c.want)
		}
	}
	for _, bad := range []string{``, `temp >`, `(temp > 1`, `temp > 1)`, `a == b == c`, `"open`, `a & b`, `a..b == 1`, `temp + 1`} {
		if _, err := Compile(bad); err == nil {
			t.Errorf("Compile(%q) should fail", bad)
		}
	}
}

func TestHealthzAndAuth(t *testing.T) {
	_, ts := newTestServer(t, Config{APIKey: "k"})
	code, out := do(t, "GET", ts.URL+"/healthz", "")
	if code != 200 || out["ok"] != true || out["service"] != "rules" || out["version"] != "0.1.0" {
		t.Fatalf("healthz = %d %v", code, out)
	}
	if code, out := do(t, "POST", ts.URL+"/inputs/x", `{}`); code != 401 || out["error"] == nil {
		t.Fatalf("no key: %d %v", code, out)
	}
	if code, _ := do(t, "GET", ts.URL+"/detector-models", "", "Authorization", "Bearer k"); code != 200 {
		t.Fatalf("with key: %d", code)
	}
}

func TestModelValidation(t *testing.T) {
	_, ts := newTestServer(t, Config{})
	bad := []string{
		`{"name":"m","input":"i"}`,
		`{"name":"m","input":"i","states":[{"name":"a"},{"name":"a"}]}`,
		`{"name":"m","input":"i","initial_state":"zz","states":[{"name":"a"}]}`,
		`{"name":"m","input":"i","states":[{"name":"a","transitions":[{"condition":"x >","next_state":"a"}]}]}`,
		`{"name":"m","input":"i","states":[{"name":"a","transitions":[{"condition":"x > 1","next_state":"nope"}]}]}`,
		`{"name":"m","input":"i","states":[{"name":"a","on_enter":[{"type":"email","url":"http://x"}]}]}`,
		`{"name":"m","input":"i","states":[{"name":"a","on_enter":[{"type":"webhook","url":"file:///etc/passwd"}]}]}`,
		`{"name":"bad name","input":"i","states":[{"name":"a"}]}`,
	}
	for _, b := range bad {
		if code, out := do(t, "POST", ts.URL+"/detector-models", b); code != 400 || out["error"] == nil {
			t.Errorf("%s: got %d %v, want 400", b, code, out)
		}
	}
}

func TestStateMachineAndWebhooks(t *testing.T) {
	type hit struct {
		path string
		body map[string]any
	}
	hits := make(chan hit, 20)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		hits <- hit{r.URL.Path, m}
	}))
	defer hook.Close()

	dir := t.TempDir()
	s, ts := newTestServer(t, Config{DataDir: dir})
	model := `{
	  "name": "overheat",
	  "input": "telemetry",
	  "key": "device.id",
	  "initial_state": "normal",
	  "states": [
	    {"name": "normal", "transitions": [
	      {"condition": "temp > 80 && status == \"running\"", "next_state": "alarm",
	       "actions": [{"type": "webhook", "url": "` + hook.URL + `/raise", "payload": {"severity": "high"}}]}
	    ]},
	    {"name": "alarm",
	     "on_enter": [{"type": "webhook", "url": "` + hook.URL + `/entered"}],
	     "transitions": [{"condition": "temp < 60", "next_state": "normal"}]}
	  ]
	}`
	if code, out := do(t, "POST", ts.URL+"/detector-models", model); code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	if code, _ := do(t, "POST", ts.URL+"/detector-models", model); code != 409 {
		t.Fatalf("duplicate: %d", code)
	}

	result := func(out map[string]any) map[string]any {
		t.Helper()
		rs := out["results"].([]any)
		if len(rs) != 1 {
			t.Fatalf("results = %v", out)
		}
		return rs[0].(map[string]any)
	}

	_, out := do(t, "POST", ts.URL+"/inputs/telemetry", `{"device":{"id":"d1"},"temp":50,"status":"running"}`)
	r := result(out)
	if r["key"] != "d1" || r["to"] != "normal" || r["transitioned"] != false || r["created"] != true {
		t.Fatalf("first input: %v", r)
	}

	_, out = do(t, "POST", ts.URL+"/inputs/telemetry", `{"device":{"id":"d1"},"temp":90,"status":"running"}`)
	r = result(out)
	if r["from"] != "normal" || r["to"] != "alarm" || r["actions_fired"].(float64) != 2 {
		t.Fatalf("hot input: %v", r)
	}
	got := map[string]map[string]any{}
	for i := 0; i < 2; i++ {
		select {
		case h := <-hits:
			got[h.path] = h.body
		case <-time.After(5 * time.Second):
			t.Fatalf("webhooks not called, got %v", got)
		}
	}
	raise := got["/raise"]
	if raise["event"] != "transition" || raise["from"] != "normal" || raise["to"] != "alarm" ||
		raise["key"] != "d1" || raise["payload"].(map[string]any)["severity"] != "high" ||
		raise["input"].(map[string]any)["temp"].(float64) != 90 || raise["text"] == "" {
		t.Fatalf("raise payload: %v", raise)
	}
	if got["/entered"]["event"] != "enter" {
		t.Fatalf("entered payload: %v", got["/entered"])
	}

	// A different device has its own detector.
	_, out = do(t, "POST", ts.URL+"/inputs/telemetry", `{"device":{"id":"d2"},"temp":95,"status":"stopped"}`)
	if r := result(out); r["key"] != "d2" || r["to"] != "normal" {
		t.Fatalf("d2: %v", r)
	}
	// Missing key field is reported, not an error.
	_, out = do(t, "POST", ts.URL+"/inputs/telemetry", `{"temp":95}`)
	if r := result(out); r["skipped"] == nil {
		t.Fatalf("missing key: %v", r)
	}
	// Unused input names are accepted with no results.
	if code, out := do(t, "POST", ts.URL+"/inputs/other", `{"x":1}`); code != 200 || len(out["results"].([]any)) != 0 {
		t.Fatalf("unused input: %d %v", code, out)
	}
	if code, _ := do(t, "POST", ts.URL+"/inputs/telemetry", `[1,2]`); code != 400 {
		t.Fatalf("non-object input: %d", code)
	}
	s.hooks.Wait()

	// State survives a restart.
	_, ts2 := newTestServer(t, Config{DataDir: dir})
	code, out := do(t, "GET", ts2.URL+"/detector-models/overheat/detectors", "")
	if code != 200 {
		t.Fatalf("detectors: %d %v", code, out)
	}
	states := map[string]string{}
	for _, d := range out["detectors"].([]any) {
		dm := d.(map[string]any)
		states[dm["key"].(string)] = dm["state"].(string)
	}
	if states["d1"] != "alarm" || states["d2"] != "normal" {
		t.Fatalf("persisted states: %v", states)
	}
	_, out = do(t, "POST", ts2.URL+"/inputs/telemetry", `{"device":{"id":"d1"},"temp":40}`)
	if r := result(out); r["from"] != "alarm" || r["to"] != "normal" || r["actions_fired"].(float64) != 0 {
		t.Fatalf("cool down: %v", r)
	}

	// Reset and delete.
	if code, _ := do(t, "DELETE", ts2.URL+"/detector-models/overheat/detectors/d2", ""); code != 204 {
		t.Fatalf("reset: %d", code)
	}
	if code, _ := do(t, "DELETE", ts2.URL+"/detector-models/overheat", ""); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := do(t, "GET", ts2.URL+"/detector-models/overheat", ""); code != 404 {
		t.Fatalf("after delete: %d", code)
	}
}

func TestPutResetsOrphanedDetectors(t *testing.T) {
	_, ts := newTestServer(t, Config{})
	do(t, "PUT", ts.URL+"/detector-models/door", `{"input":"door","states":[
		{"name":"closed","transitions":[{"condition":"open","next_state":"open"}]},
		{"name":"open"}]}`)
	_, out := do(t, "POST", ts.URL+"/inputs/door", `{"open":true}`)
	if out["results"].([]any)[0].(map[string]any)["to"] != "open" {
		t.Fatalf("door: %v", out)
	}
	if code, out := do(t, "PUT", ts.URL+"/detector-models/door", `{"input":"door","states":[{"name":"closed"},{"name":"ajar"}]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	_, out = do(t, "GET", ts.URL+"/detector-models/door/detectors", "")
	if st := out["detectors"].([]any)[0].(map[string]any)["state"]; st != "closed" {
		t.Fatalf("orphaned detector should reset to initial, got %v", st)
	}
}

func TestNonASCIIFieldNames(t *testing.T) {
	e, err := Compile(`température > 30 && état.été == "sí"`)
	if err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"température": 31.0, "état": map[string]any{"été": "sí"}}
	if e.Eval(in) != true {
		t.Fatal("non-ASCII fields did not match")
	}
}

// The parser and Eval recurse, so nesting is bounded rather than left to the
// size of the request.
func TestDeepNestingIsRejected(t *testing.T) {
	_, ts := newTestServer(t, Config{})
	n := 500_000
	for _, cond := range []string{strings.Repeat("(", n) + "a" + strings.Repeat(")", n), strings.Repeat("!", 2*n) + "a"} {
		body := `{"name":"m","input":"i","states":[{"name":"s","transitions":[{"condition":"` + cond + `","next_state":"s"}]}]}`
		if len(body) > 1<<20 {
			t.Fatalf("test body is over the request limit: %d", len(body))
		}
		if code, _ := do(t, "POST", ts.URL+"/detector-models", body); code != 400 {
			t.Fatalf("deeply nested condition: %d, want 400", code)
		}
	}
	if _, err := Compile(strings.Repeat("(", 50) + "a" + strings.Repeat(")", 50)); err != nil {
		t.Fatalf("reasonable nesting rejected: %v", err)
	}
}
