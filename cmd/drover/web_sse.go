package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// handleEvents streams SSE: "runs" every second, plus "snapshot" with ?run=
// and "tail" with ?call=, and a keep-alive comment every 15s. It exits on
// disconnect or shutdown with no goroutine or ticker left behind.
func (s *webServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	runID := r.URL.Query().Get("run")
	if runID != "" && validateRunDir(runsDir(s.stateDir), runID) != nil {
		http.Error(w, "bad run", http.StatusBadRequest)
		return
	}
	callSel := r.URL.Query().Get("call")
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	event := func(name string, payload any) bool {
		data, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
		flusher.Flush()
		return err == nil
	}
	send := func() bool {
		now := time.Now()
		if !event("runs", s.runsPayload(now)) {
			return false
		}
		// An empty runID fails validation: the overview scope. A run that
		// vanished mid-stream just drops its snapshot and tail events.
		wr, err := s.loadWebRun(runID, now)
		if err != nil {
			return true
		}
		if !event("snapshot", s.detailPayload(wr)) {
			return false
		}
		if c, cerr := resolveCall(wr.snap, callSel); cerr == nil {
			return event("tail", s.buildTail(wr, c, 120))
		}
		return true
	}
	if !send() {
		return
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			if !send() {
				return
			}
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
