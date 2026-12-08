package main

import (
	"bufio"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed ui/index.html ui/app.css ui/app.js
var uiAssets embed.FS

type uiStateResponse struct {
	Live      bool         `json:"live"`
	Connected bool         `json:"connected"`
	BotUser   string       `json:"botUser,omitempty"`
	Events    []QueueEvent `json:"events"`
	Traces    []TraceEntry `json:"traces"`
}

func runUI(cfg Config, client *DaemonClient, listenAddr string) error {
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = "127.0.0.1:7337"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen ui %s: %w", listenAddr, err)
	}
	logger := log.New(os.Stderr, "", log.LstdFlags)
	srv := &http.Server{Handler: newStandaloneUIHandler(cfg.StateDir, client)}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	logger.Printf("intern ui listening on http://%s (state=%s)", ln.Addr().String(), cfg.StateDir)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newDaemonUIHandler(d *Daemon) http.Handler {
	mux := http.NewServeMux()
	registerUIAssets(mux)
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, _ *http.Request) {
		d.mu.RLock()
		connected := d.connected
		botUser := d.self.Username
		d.mu.RUnlock()
		events := d.queue.Events()
		if events == nil {
			events = []QueueEvent{}
		}
		traces := d.traces.List(0, 0)
		writeJSON(w, http.StatusOK, uiStateResponse{
			Live:      true,
			Connected: connected,
			BotUser:   botUser,
			Events:    events,
			Traces:    traces,
		})
	})
	mux.HandleFunc("GET /api/stream", d.handleTracesStream)
	return mux
}

func newStandaloneUIHandler(stateDir string, client *DaemonClient) http.Handler {
	mux := http.NewServeMux()
	registerUIAssets(mux)
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, _ *http.Request) {
		resp, err := loadStandaloneUIState(stateDir, client)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("GET /api/stream", func(w http.ResponseWriter, r *http.Request) {
		serveStandaloneUIStream(w, r, stateDir, client)
	})
	return mux
}

func registerUIAssets(mux *http.ServeMux) {
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		serveEmbeddedAsset(w, "ui/index.html", "text/html; charset=utf-8")
	})
	mux.HandleFunc("GET /app.css", func(w http.ResponseWriter, _ *http.Request) {
		serveEmbeddedAsset(w, "ui/app.css", "text/css; charset=utf-8")
	})
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, _ *http.Request) {
		serveEmbeddedAsset(w, "ui/app.js", "application/javascript; charset=utf-8")
	})
}

func serveEmbeddedAsset(w http.ResponseWriter, name, contentType string) {
	raw, err := uiAssets.ReadFile(name)
	if err != nil {
		http.Error(w, "missing asset", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func loadStandaloneUIState(stateDir string, client *DaemonClient) (uiStateResponse, error) {
	if client != nil {
		if events, traces, err := client.Traces(0, 0); err == nil {
			resp := uiStateResponse{
				Live:   true,
				Events: events,
				Traces: traces,
			}
			if resp.Events == nil {
				resp.Events = []QueueEvent{}
			}
			if resp.Traces == nil {
				resp.Traces = []TraceEntry{}
			}
			if st, err := client.Status(); err == nil {
				resp.Connected = st.Connected
				resp.BotUser = st.BotUser
			}
			return resp, nil
		}
	}
	events, err := readEventsFile(filepath.Join(stateDir, "events.jsonl"))
	if err != nil {
		return uiStateResponse{}, err
	}
	traces, err := readTracesFile(filepath.Join(stateDir, "traces.jsonl"))
	if err != nil {
		return uiStateResponse{}, err
	}
	if events == nil {
		events = []QueueEvent{}
	}
	if traces == nil {
		traces = []TraceEntry{}
	}
	return uiStateResponse{
		Live:      false,
		Connected: false,
		Events:    events,
		Traces:    traces,
	}, nil
}

func serveStandaloneUIStream(w http.ResponseWriter, r *http.Request, stateDir string, client *DaemonClient) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	if client != nil {
		if resp, err := client.StreamTraces(r.Context()); err == nil {
			defer resp.Body.Close()
			statusPayload := map[string]any{"live": true}
			if st, err := client.Status(); err == nil {
				statusPayload["connected"] = st.Connected
				statusPayload["botUser"] = st.BotUser
			}
			_ = writeSSE(w, "status", statusPayload)
			flusher.Flush()
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
			for sc.Scan() {
				if _, err := io.WriteString(w, sc.Text()+"\n"); err != nil {
					return
				}
				flusher.Flush()
			}
			return
		}
	}

	_ = writeSSE(w, "status", map[string]any{"live": false})
	flusher.Flush()

	eventsPath := filepath.Join(stateDir, "events.jsonl")
	tracesPath := filepath.Join(stateDir, "traces.jsonl")
	var lastEventSeq int64
	var lastTraceSeq int64
	if evs, err := readEventsFile(eventsPath); err == nil {
		for _, ev := range evs {
			if ev.Seq > lastEventSeq {
				lastEventSeq = ev.Seq
			}
		}
	}
	if trs, err := readTracesFile(tracesPath); err == nil {
		for _, tr := range trs {
			if tr.Seq > lastTraceSeq {
				lastTraceSeq = tr.Seq
			}
		}
	}

	poll := time.NewTicker(1 * time.Second)
	defer poll.Stop()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-poll.C:
			if evs, err := readEventsFile(eventsPath); err == nil {
				for _, ev := range evs {
					if ev.Seq > lastEventSeq {
						if writeSSE(w, "event", ev) != nil {
							return
						}
						flusher.Flush()
						lastEventSeq = ev.Seq
					}
				}
			}
			if trs, err := readTracesFile(tracesPath); err == nil {
				for _, tr := range trs {
					if tr.Seq > lastTraceSeq {
						if writeSSE(w, "trace", tr) != nil {
							return
						}
						flusher.Flush()
						lastTraceSeq = tr.Seq
					}
				}
			}
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
