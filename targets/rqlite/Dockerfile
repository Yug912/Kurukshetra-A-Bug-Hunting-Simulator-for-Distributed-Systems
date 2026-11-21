# kuru/rqlite — the official rqlite image plus the Kurukshetra shim.
# Build from the repo root: docker build -t kuru/rqlite -f targets/rqlite/Dockerfile .
FROM golang:1.26 AS shim
WORKDIR /src
COPY go.mod go.sum ./
COPY targets/rqlite/shim/ targets/rqlite/shim/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /kuru-rqlite-shim ./targets/rqlite/shim

FROM rqlite/rqlite:10.7.4
USER root
COPY --from=shim /kuru-rqlite-shim /usr/local/bin/kuru-rqlite-shim
ENV PEER_LISTEN=:7000 CLIENT_LISTEN=:8080 DATA_DIR=/data RQLITED_BIN=/bin/rqlited
EXPOSE 7000 8080
VOLUME /data
ENTRYPOINT ["/usr/local/bin/kuru-rqlite-shim"]
