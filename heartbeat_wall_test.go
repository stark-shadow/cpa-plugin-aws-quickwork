package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func decodeHeartbeatFixtureFrame(messageType int, data []byte) (capturedSessionEvent, bool) {
	var wrapper struct {
		EventType string `json:"eventType"`
		Payload   struct {
			Payload string `json:"payload"`
		} `json:"payload"`
	}
	var event capturedSessionEvent
	if messageType != websocket.BinaryMessage || json.Unmarshal(data, &wrapper) != nil || wrapper.EventType != "rawInputEvent" {
		return event, false
	}
	inner, err := base64.StdEncoding.DecodeString(wrapper.Payload.Payload)
	if err != nil || json.Unmarshal(inner, &event) != nil {
		return event, false
	}
	return event, true
}

// Run against the unmodified 25s heartbeat cadence with QUICKWORK_HEARTBEAT_WALL=1.
// The baseline overlay intentionally starts the original, control-only worker.
func TestQuickWorkHeartbeatWallClock(t *testing.T) {
	if os.Getenv("QUICKWORK_HEARTBEAT_WALL") != "1" {
		t.Skip("real-time loopback fixture (about 110s); enable with QUICKWORK_HEARTBEAT_WALL=1")
	}
	old := os.Getenv("QUICKWORK_HEARTBEAT_OLD") == "1"
	const idle, finish = 95 * time.Second, 110 * time.Second
	var control, application atomic.Int32
	handled := make(chan struct{})
	var begin time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handled)
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		defer c.SetReadDeadline(time.Time{})
		c.SetPingHandler(func(string) error {
			control.Add(1)
			return c.WriteControl(websocket.PongMessage, []byte("pong"), time.Now().Add(time.Second))
		})
		var mu sync.Mutex
		write := func(raw string) {
			mu.Lock()
			defer mu.Unlock()
			_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_ = c.WriteMessage(websocket.BinaryMessage, eventPacket([]byte(raw)))
		}
		terminal := time.AfterFunc(finish, func() {
			write(`{"type":"turn_completed","thread_id":"fixture","event_id":"finished","payload":{}}`)
			_ = c.Close()
		})
		defer terminal.Stop()
		_ = c.SetReadDeadline(time.Now().Add(idle))
		for {
			mt, data, err := c.ReadMessage()
			if err != nil {
				if timeout, ok := err.(interface{ Timeout() bool }); ok && timeout.Timeout() {
					write(`{"type":"error","thread_id":"fixture","payload":{"message":"fixture idle: no application frame for 95s"}}`)
				}
				return
			}
			ev, ok := decodeHeartbeatFixtureFrame(mt, data)
			if !ok || ev.Type != "ping" {
				continue
			}
			ts, ok := ev.Payload["timestamp"].(float64)
			if !ok || len(ev.Payload) != 1 || time.Since(time.UnixMilli(int64(ts))).Abs() > 2*time.Second {
				t.Errorf("invalid app heartbeat: %v", ev)
				return
			}
			application.Add(1)
			_ = c.SetReadDeadline(time.Now().Add(idle))
			// Intentionally never send an application pong.
		}
	}))
	t.Cleanup(server.Close)
	begin = time.Now()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := newChatSession(&generation{ctx: context.Background()}, "fixture", "", "", "working")
	s.conn = c
	s.ready = true
	t.Cleanup(func() { s.fail(context.Canceled); <-handled })
	// Prevent real dials: this fixture should not reconnect or replay a turn.
	s.dial = func(context.Context, pluginapi.ExecutorRequest, *credential, string, string, string, *bool, hostCallback, oauthTransport) (*websocket.Conn, *pluginabi.Error) {
		return nil, &pluginabi.Error{Code: pluginabi.ErrorCodeTransientTransport, Message: "loopback dial blocked"}
	}
	waiter, failure := s.openTurn("fixture")
	if failure != nil {
		t.Fatal(failure)
	}
	go s.readLoop(c)
	// BASELINE_START
	ctx, cancel := context.WithTimeout(context.Background(), finish+15*time.Second)
	defer cancel()
	data, err := waiter.read(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(begin).Round(time.Millisecond)
	if old {
		if !strings.Contains(string(data), "fixture idle") || control.Load() < 3 || application.Load() != 0 || elapsed < idle {
			t.Fatalf("baseline mismatch: elapsed=%s app=%d control=%d data=%s", elapsed, application.Load(), control.Load(), data)
		}
	} else {
		if !strings.Contains(string(data), "turn_completed") || control.Load() < 4 || application.Load() < 4 || elapsed < finish {
			t.Fatalf("candidate mismatch: elapsed=%s app=%d control=%d data=%s", elapsed, application.Load(), control.Load(), data)
		}
	}
	t.Logf("elapsed=%s control_ping=%d application_ping=%d event=%s", elapsed, control.Load(), application.Load(), data)
}
