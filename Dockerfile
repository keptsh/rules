# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/rules . \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/rules /rules
COPY --from=build --chown=65532:65532 /out/data /data
ENV KEPT_DATA=/data
USER nonroot:nonroot
EXPOSE 8084
VOLUME ["/data"]
ENTRYPOINT ["/rules"]
