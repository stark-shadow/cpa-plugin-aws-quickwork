package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type observedHeartbeat struct {
	connection int32
	controls   int
	event      capturedSessionEvent
}

func TestQuickWorkHeartbeatMultiplexAndResume(t *testing.T) {
	frames := make(chan observedHeartbeat, 256)
	var connections atomic.Int32
	drained := make(chan struct{})
	closeFirst := make(chan struct{})
	var closeOnce sync.Once
	disconnect := func() { closeOnce.Do(func() { close(closeFirst) }) }
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		id := connections.Add(1)
		if id == 1 {
			defer close(drained)
			go func() {
				select {
				case <-closeFirst:
					_ = c.Close()
				case <-done:
				}
			}()
		}
		write := func(raw string) {
			_ = c.SetWriteDeadline(time.Now().Add(time.Second))
			if err := c.WriteMessage(websocket.BinaryMessage, eventPacket([]byte(raw))); err != nil {
				t.Error(err)
			}
		}
		if id == 2 {
			write(`{"type":"connected","payload":{}}`)
		}
		controls := 0
		c.SetPingHandler(func(string) error {
			controls++
			return c.WriteControl(websocket.PongMessage, []byte("pong"), time.Now().Add(time.Second))
		})
		for {
			mt, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			ev, ok := decodeHeartbeatFixtureFrame(mt, data)
			if !ok {
				t.Error("malformed frame on fixture")
				return
			}
			select {
			case frames <- observedHeartbeat{id, controls, ev}:
			case <-done:
				return
			}
			switch {
			case id == 1 && ev.Type == "user_message":
				sessionID, _ := ev.Payload["session_id"].(string)
				write(fmt.Sprintf(`{"type":"text_delta","thread_id":%q,"event_id":%q,"payload":{"delta":"starting"}}`, sessionID, "cursor-"+sessionID))
			case id == 1 && ev.Type == "ping":
				write(`{"type":"status","thread_id":"a","event_id":"bogus-cursor","last_event_id":"bogus-last","payload":{"status":"pong"}}`)
				write(`{"type":"status","event_id":"anonymous-pong","payload":{"status":"pong"}}`)
				write(fmt.Sprintf(`{"type":"status","thread_id":"b","event_id":%q,"payload":{"status":"working"}}`, fmt.Sprintf("working-%d", controls)))
			case id == 2 && ev.Type == "stream_resume":
				sessionID, _ := ev.Payload["session_id"].(string)
				write(fmt.Sprintf(`{"type":"turn_completed","thread_id":%q,"event_id":%q,"payload":{}}`, sessionID, "complete-"+sessionID))
			}
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(done); disconnect() })
	addr := "ws" + strings.TrimPrefix(server.URL, "http")
	dial := func() (*websocket.Conn, error) { c, _, err := websocket.DefaultDialer.Dial(addr, nil); return c, err }
	old, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	gctx, gcancel := context.WithCancel(context.Background())
	t.Cleanup(gcancel)
	s := newChatSession(&generation{ctx: gctx}, "fixture", "outpost", "outpost-name", "working")
	if s.heartbeatInterval != 25*time.Second {
		t.Fatalf("production heartbeat cadence = %s", s.heartbeatInterval)
	}
	s.heartbeatInterval = 80 * time.Millisecond
	s.conn, s.ready, s.actor = old, true, "actor"
	t.Cleanup(func() { s.fail(context.Canceled) })
	s.dial = func(context.Context, pluginapi.ExecutorRequest, *credential, string, string, string, *bool, hostCallback, oauthTransport) (*websocket.Conn, *pluginabi.Error) {
		c, err := dial()
		if err != nil {
			return nil, &pluginabi.Error{Code: pluginabi.ErrorCodeTransientTransport, Message: err.Error()}
		}
		return c, nil
	}
	a, failure := s.openTurn("a")
	if failure != nil {
		t.Fatal(failure)
	}
	b, failure := s.openTurn("b")
	if failure != nil {
		t.Fatal(failure)
	}
	go s.readLoop(old)
	// The fixture opens two active turns on the same socket, as production does.
	for _, thread := range []string{"a", "b"} {
		if err := s.subscribe(thread); err != nil {
			t.Fatal(err)
		}
		if err := s.send("user_message", map[string]any{"session_id": thread}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	read := func(w *sessionWaiter, kind string) capturedSessionEvent {
		t.Helper()
		raw, err := w.read(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		var ev capturedSessionEvent
		if json.Unmarshal(raw, &ev) != nil || ev.Type != kind {
			t.Fatalf("want %s, got %s", kind, raw)
		}
		return ev
	}
	read(a, "text_delta")
	read(b, "text_delta")
	for i := 1; i <= 3; i++ {
		status := read(b, "status")
		if status.Payload["status"] != "working" {
			t.Fatalf("non-heartbeat status was displaced: %+v", status)
		}
	}
	s.mu.Lock()
	cursorA := s.lastEventID["a"]
	cursorB := s.lastEventID["b"]
	frameA := s.lastFrameID["a"]
	s.mu.Unlock()
	if cursorA != "cursor-a" || frameA != "cursor-a" || !strings.HasPrefix(cursorB, "working-") || len(a.ch) != 0 {
		t.Fatalf("pong leaked to thread or cursor: a=%q b=%q frame_a=%q queue_a=%d", cursorA, cursorB, frameA, len(a.ch))
	}
	disconnect()
	select {
	case <-drained:
	case <-ctx.Done():
		t.Fatal("old socket did not close")
	}
	read(a, "turn_completed")
	for {
		raw, err := b.read(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		var ev capturedSessionEvent
		if json.Unmarshal(raw, &ev) != nil {
			t.Fatalf("bad event: %s", raw)
		}
		if ev.Type == "turn_completed" {
			break
		}
		if ev.Type != "status" || ev.Payload["status"] != "working" {
			t.Fatalf("unexpected event routed to b: %s", raw)
		}
	}
	replay := 0
	var lastControl [3]int
	var pings [3]int
	resumed := map[string]bool{}
	for pings[2] < 3 || len(resumed) < 2 {
		select {
		case f := <-frames:
			if f.connection > 2 {
				t.Fatalf("extra socket: %+v", f)
			}
			switch f.event.Type {
			case "ping":
				val, ok := f.event.Payload["timestamp"].(float64)
				if !ok || len(f.event.Payload) != 1 || time.Since(time.UnixMilli(int64(val))).Abs() > 3*time.Second {
					t.Fatalf("bad heartbeat payload: %+v", f)
				}
				if f.controls != lastControl[f.connection]+1 {
					t.Fatalf("expected one app ping per control tick: %+v after control %d", f, lastControl[f.connection])
				}
				lastControl[f.connection] = f.controls
				pings[f.connection]++
			case "session_connect":
				if f.connection == 2 {
					thread, _ := f.event.Payload["session_id"].(string)
					cursor, _ := f.event.Payload["last_event_id"].(string)
					if thread == "a" && cursor != "cursor-a" || thread == "b" && !strings.HasPrefix(cursor, "working-") {
						t.Fatalf("bad resume cursor: %+v", f)
					}
				}
			case "stream_resume":
				if f.connection != 2 {
					t.Fatalf("resumed on old connection: %+v", f)
				}
				thread, _ := f.event.Payload["session_id"].(string)
				resumed[thread] = true
			case "user_message":
				if f.connection == 2 {
					replay++
				}
			}
		case <-ctx.Done():
			t.Fatalf("expected heartbeats and two resumed turns; pings=%+v resumed=%+v", pings, resumed)
		}
	}
	if pings[1] < 3 || replay != 0 || connections.Load() != 2 || !resumed["a"] || !resumed["b"] {
		t.Fatalf("pings=%v replays=%d sockets=%d resumed=%v", pings, replay, connections.Load(), resumed)
	}
	t.Logf("two active turns, initial_app_ping=%d replacement_app_ping=%d sockets=%d replay=%d", pings[1], pings[2], connections.Load(), replay)
}

func TestQuickWorkHeartbeatWorkerRetiresOnOldConnection(t *testing.T) {
	frames := make(chan capturedSessionEvent, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		for {
			kind, raw, err := c.ReadMessage()
			if err != nil {
				return
			}
			if ev, ok := decodeHeartbeatFixtureFrame(kind, raw); ok {
				frames <- ev
			}
		}
	}))
	t.Cleanup(srv.Close)
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	s := newChatSession(&generation{ctx: context.Background()}, "fixture", "", "", "working")
	s.heartbeatInterval = 35 * time.Millisecond
	s.conn, s.ready = c, true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := make(chan struct{})
	go func() { defer close(exited); s.pingLoop(ctx, c) }()
	select {
	case ev := <-frames:
		if ev.Type != "ping" {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old worker not running")
	}
	s.mu.Lock()
	s.conn = nil // Leave the superseded socket open so cancellation is distinguishable from a failed write.
	s.mu.Unlock()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("superseded heartbeat worker did not exit")
	}
}

func TestQuickWorkHeartbeatUnscopedPongDoesNotWakeSoleTurn(t *testing.T) {
	// Unscoped frames would normally be routed to the only waiter.
	c := new(websocket.Conn)
	s := newChatSession(&generation{ctx: context.Background()}, "fixture", "", "", "working")
	s.conn, s.ready = c, true
	s.lastEnd["a"] = time.Now()
	w, failure := s.openTurn("a")
	if failure != nil {
		t.Fatal(failure)
	}
	s.dispatch([]byte(`{"type":"status","payload":{"status":"pong"}}`), c)
	s.dispatch([]byte(`{"type":"pong","event_id":"bogus-pong-cursor"}`), c)
	s.dispatch([]byte(`{"type":"status","payload":{"status":"working"}}`), c)
	s.dispatch([]byte(`{"type":"turn_completed","thread_id":"a"}`), c)
	if !w.guard || len(w.ch) != 1 {
		t.Fatalf("guard=%v queue=%d", w.guard, len(w.ch))
	}
	if raw := <-w.ch; !strings.Contains(string(raw), `"working"`) {
		t.Fatalf("want ordinary status, got %s", raw)
	}
}

func TestQuickWorkHeartbeatPerformChat(t *testing.T) {
	for _, complete := range []bool{true, false} {
		name := "PongDoesNotCountAsFirstActivity"
		if complete {
			name = "ModelOutputAndTerminalStillReachCaller"
		}
		t.Run(name, func(t *testing.T) {
			var appPings atomic.Int32
			var submissions atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				var thread string
				send := func(raw string) bool {
					_ = c.SetWriteDeadline(time.Now().Add(time.Second))
					return c.WriteMessage(websocket.BinaryMessage, eventPacket([]byte(raw))) == nil
				}
				for {
					mt, raw, err := c.ReadMessage()
					if err != nil {
						return
					}
					ev, ok := decodeHeartbeatFixtureFrame(mt, raw)
					if !ok {
						t.Error("invalid fixture envelope")
						return
					}
					switch ev.Type {
					case "user_message":
						thread, _ = ev.Payload["thread_id"].(string)
						submissions.Add(1)
					case "ping":
						if thread == "" {
							continue
						}
						n := appPings.Add(1)
						if !send(fmt.Sprintf(`{"type":"status","thread_id":%q,"event_id":"not-real-progress","payload":{"status":"pong","delta":"never emit me"}}`, thread)) {
							return
						}
						if complete && n == 3 {
							if !send(fmt.Sprintf(`{"type":"text_delta","thread_id":%q,"event_id":"model-output","payload":{"delta":"fixture answer"}}`, thread)) {
								return
							}
							_ = send(fmt.Sprintf(`{"type":"turn_completed","thread_id":%q,"event_id":"terminal","payload":{}}`, thread))
						}
					}
				}
			}))
			t.Cleanup(server.Close)
			c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			s := newChatSession(&generation{ctx: context.Background()}, "fixture", "", "", "working")
			s.heartbeatInterval = 25 * time.Millisecond
			s.conn, s.ready, s.actor = c, true, "fixture"
			t.Cleanup(func() { s.fail(context.Canceled) })
			go s.readLoop(c)
			input, failure := prepareChat(pluginapi.ExecutorRequest{
				Model: id + "-smart", Format: "openai", SourceFormat: "openai",
				Payload: []byte(`{"messages":[{"role":"user","content":"synthetic message"}]}`),
			})
			if failure != nil {
				t.Fatal(failure)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var emitted strings.Builder
			firstTimeout := 250 * time.Millisecond
			if complete {
				firstTimeout = 2 * time.Second
			}
			result, failure := performChat(ctx, nil, input, credential{Actor: "fixture"}, chatOptions{session: s, firstTokenTimeout: firstTimeout}, func(delta string) bool {
				emitted.WriteString(delta)
				return true
			})
			if submissions.Load() != 1 || appPings.Load() < 2 {
				t.Fatalf("submitted=%d pings=%d", submissions.Load(), appPings.Load())
			}
			if complete {
				if failure != nil || result.ThreadID == "" || emitted.String() != "fixture answer" {
					t.Fatalf("result=%+v failure=%v emitted=%q", result, failure, emitted.String())
				}
			} else if failure == nil || failure.HTTPStatus != 504 || !strings.Contains(failure.Message, "first turn activity") || emitted.Len() != 0 || ctx.Err() != nil {
				t.Fatalf("result=%+v failure=%v emitted=%q context=%v", result, failure, emitted.String(), ctx.Err())
			}
		})
	}
}
