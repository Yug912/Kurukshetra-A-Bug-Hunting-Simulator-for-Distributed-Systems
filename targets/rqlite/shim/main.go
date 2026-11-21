// Command kuru-rqlite-shim runs one rqlite node under Kurukshetra's node protocol.
//
// rqlite nodes learn each other's Raft addresses and dial them directly, so every
// node must advertise one stable address. Kurukshetra hands each node its own
// proxy address for every peer. As in the etcd target, the shim bridges the two:
// node <id> advertises <id>:<7100+i>, every ID resolves to 127.0.0.1 inside the
// container, and the shim forwards 127.0.0.1:<7100+i> to PEERS[<id>] (or to this
// node's own Raft port). rqlite multiplexes Raft and its cluster service (write
// and query forwarding to the leader) on that port, so all node-to-node traffic
// goes through the proxy as TCP streams (mode: tcp).
//
// On CLIENT_LISTEN the shim speaks Kurukshetra's key-value API and translates it
// to SQL on a table kv(k TEXT PRIMARY KEY, v TEXT) through the local rqlite node:
//
//	GET  /kv/{key}       SELECT v FROM kv WHERE k=?           (read level from RQLITE_READ_LEVEL)
//	PUT  /kv/{key}       INSERT ... ON CONFLICT DO UPDATE
//	POST /kv/{key}/cas   UPDATE ... WHERE v=expect  (or INSERT ... WHERE NOT EXISTS for expect "")
//	GET  /kuru/health    200 once rqlite is ready and the table exists
//	POST /kuru/clock     404 (rqlite has no clock hook)
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	advertiseBase = 7100
	rqliteHTTP    = "127.0.0.1:4001"
)

// Config is the node configuration from the environment (docs/PROTOCOL.md).
type Config struct {
	ID           string
	Peers        map[string]string
	PeerListen   string
	ClientListen string
	DataDir      string
	Bin          string
	HostsFile    string
	ReadLevel    string
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func parsePeers(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, addr, ok := strings.Cut(part, "=")
		if !ok || id == "" || addr == "" {
			return nil, fmt.Errorf("bad PEERS entry %q", part)
		}
		out[id] = addr
	}
	return out, nil
}

// IDs returns every node ID (this node and its peers), sorted.
func (c Config) IDs() []string {
	ids := []string{c.ID}
	for id := range c.Peers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (c Config) advertise(id string) string {
	for i, x := range c.IDs() {
		if x == id {
			return fmt.Sprintf("%s:%d", id, advertiseBase+i)
		}
	}
	return ""
}

func (c Config) peerPort() string {
	_, port, err := net.SplitHostPort(c.PeerListen)
	if err != nil || port == "" {
		return "7000"
	}
	return port
}

// Args returns the rqlited command line for this node.
func (c Config) Args() []string {
	var join []string
	for _, id := range c.IDs() {
		join = append(join, c.advertise(id))
	}
	return []string{
		"-node-id", c.ID,
		"-http-addr", rqliteHTTP,
		"-raft-addr", "0.0.0.0:" + c.peerPort(),
		"-raft-adv-addr", c.advertise(c.ID),
		"-bootstrap-expect", fmt.Sprint(len(c.IDs())),
		"-join", strings.Join(join, ","),
		"-join-interval", "1s",
		"-join-attempts", "120",
		filepath.Join(c.DataDir, "rqlite"),
	}
}

// Forwards maps each local listen address to its target: peers go to PEERS, self to the own Raft port.
func (c Config) Forwards() map[string]string {
	out := map[string]string{}
	for _, id := range c.IDs() {
		_, port, _ := net.SplitHostPort(c.advertise(id))
		local := "127.0.0.1:" + port
		if id == c.ID {
			out[local] = "127.0.0.1:" + c.peerPort()
		} else {
			out[local] = c.Peers[id]
		}
	}
	return out
}

func addHosts(path string, ids []string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	line := "127.0.0.1 " + strings.Join(ids, " ")
	if strings.Contains(string(b), line) {
		return nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(f, "\n%s\n", line); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func forward(ctx context.Context, ln net.Listener, target string) {
	go func() { <-ctx.Done(); _ = ln.Close() }()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go pipe(conn, target)
	}
}

func pipe(in net.Conn, target string) {
	defer func() { _ = in.Close() }()
	out, err := net.DialTimeout("tcp", target, 2*time.Second)
	if err != nil {
		return
	}
	defer func() { _ = out.Close() }()
	var wg sync.WaitGroup
	wg.Add(2)
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}
	go cp(out, in)
	go cp(in, out)
	wg.Wait()
}

// ---- rqlite HTTP client ----

type sqlResult struct {
	Values       [][]any `json:"values"`
	RowsAffected int64   `json:"rows_affected"`
	Error        string  `json:"error"`
}

type sqlResponse struct {
	Results []sqlResult `json:"results"`
	Error   string      `json:"error"`
}

var client = &http.Client{Timeout: 5 * time.Second}

// call posts one parameterized statement to /db/<op> and returns its result.
// status is the HTTP status from rqlite; err covers transport and decode failures.
func call(ctx context.Context, op, query string, stmt ...any) (sqlResult, int, error) {
	body, _ := json.Marshal([][]any{stmt})
	url := "http://" + rqliteHTTP + "/db/" + op
	if query != "" {
		url += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return sqlResult{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return sqlResult{}, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out sqlResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return sqlResult{}, resp.StatusCode, fmt.Errorf("rqlite %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out.Error != "" {
		return sqlResult{}, resp.StatusCode, errors.New(out.Error)
	}
	if len(out.Results) == 0 {
		return sqlResult{}, resp.StatusCode, errors.New("no result")
	}
	if out.Results[0].Error != "" {
		return out.Results[0], resp.StatusCode, errors.New(out.Results[0].Error)
	}
	return out.Results[0], resp.StatusCode, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// writeErr: a failed write may still have been applied, so it is "unknown" (504) to the workload.
func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "unknown: " + err.Error()})
}

func handler(c Config, ready *atomic.Bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /kuru/health", func(w http.ResponseWriter, r *http.Request) {
		st, leader := status(r.Context())
		code := http.StatusOK
		if !ready.Load() {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]any{"node": c.ID, "state": st, "leader": leader, "term": 0})
	})
	mux.HandleFunc("/kuru/clock", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "clock skew not supported by rqlite"})
	})
	mux.HandleFunc("GET /kv/{key}", func(w http.ResponseWriter, r *http.Request) {
		res, _, err := call(r.Context(), "query", "level="+c.ReadLevel, "SELECT v FROM kv WHERE k=?", r.PathValue("key"))
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable: " + err.Error()})
			return
		}
		if len(res.Values) == 0 || len(res.Values[0]) == 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"value": fmt.Sprint(res.Values[0][0])})
	})
	mux.HandleFunc("PUT /kv/{key}", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Value string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		if _, _, err := call(r.Context(), "execute", "", "INSERT INTO kv(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", r.PathValue("key"), b.Value); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /kv/{key}/cas", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Expect string `json:"expect"`
			Value  string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		k := r.PathValue("key")
		var res sqlResult
		var err error
		if b.Expect == "" {
			res, _, err = call(r.Context(), "execute", "", "INSERT INTO kv(k,v) SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM kv WHERE k=?)", k, b.Value, k)
		} else {
			res, _, err = call(r.Context(), "execute", "", "UPDATE kv SET v=? WHERE k=? AND v=?", b.Value, k, b.Expect)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		if res.RowsAffected == 0 {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "cas_mismatch"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return mux
}

// status reads the node's Raft state and leader from rqlite's /status.
func status(ctx context.Context) (string, string) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+rqliteHTTP+"/status", nil)
	resp, err := client.Do(req)
	if err != nil {
		return "down", ""
	}
	defer func() { _ = resp.Body.Close() }()
	var s struct {
		Store struct {
			Raft struct {
				State string `json:"state"`
			} `json:"raft"`
			Leader struct {
				NodeID string `json:"node_id"`
			} `json:"leader"`
		} `json:"store"`
	}
	if json.NewDecoder(resp.Body).Decode(&s) != nil {
		return "unknown", ""
	}
	return strings.ToLower(s.Store.Raft.State), s.Store.Leader.NodeID
}

// prepare waits for rqlite and creates the table (idempotent; every node does it).
func prepare(ctx context.Context, ready *atomic.Bool) {
	for ctx.Err() == nil {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _, err := call(cctx, "execute", "", "CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT)")
		cancel()
		if err == nil {
			ready.Store(true)
			log.Printf("ready: table kv exists")
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func main() {
	log.SetPrefix("kuru-rqlite-shim ")
	peers, err := parsePeers(os.Getenv("PEERS"))
	if err != nil {
		log.Fatal(err)
	}
	c := Config{
		ID:           os.Getenv("NODE_ID"),
		Peers:        peers,
		PeerListen:   envOr("PEER_LISTEN", ":7000"),
		ClientListen: envOr("CLIENT_LISTEN", ":8080"),
		DataDir:      envOr("DATA_DIR", "/data"),
		Bin:          envOr("RQLITED_BIN", "/bin/rqlited"),
		HostsFile:    envOr("HOSTS_FILE", "/etc/hosts"),
		ReadLevel:    envOr("RQLITE_READ_LEVEL", "weak"),
	}
	if c.ID == "" {
		log.Fatal("NODE_ID is required")
	}
	if err := run(c); err != nil {
		log.Fatal(err)
	}
}

func run(c Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := addHosts(c.HostsFile, c.IDs()); err != nil {
		return fmt.Errorf("hosts: %w", err)
	}
	for local, target := range c.Forwards() {
		ln, err := net.Listen("tcp", local)
		if err != nil {
			return fmt.Errorf("forward %s: %w", local, err)
		}
		go forward(ctx, ln, target)
	}
	var ready atomic.Bool
	srv := &http.Server{Addr: c.ClientListen, Handler: handler(c, &ready), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("client server: %v", err)
		}
	}()
	if err := os.MkdirAll(filepath.Join(c.DataDir, "rqlite"), 0o755); err != nil {
		return fmt.Errorf("data dir: %w", err)
	}
	cmd := exec.Command(c.Bin, c.Args()...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	log.Printf("starting %s %s (read level %s)", c.Bin, strings.Join(c.Args(), " "), c.ReadLevel)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start rqlited: %w", err)
	}
	go prepare(ctx, &ready)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return fmt.Errorf("rqlited exited: %v", err)
	case <-ctx.Done():
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if err := <-done; err != nil {
			log.Printf("rqlited stopped: %v", err)
		}
		return nil
	}
}
