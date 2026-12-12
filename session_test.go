package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSessionReconnectsAndResubscribes(t *testing.T) {
	var connections atomic.Int32
	frames := make(chan capturedSessionEvent, 32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		if connections.Add(1) == 1 {
			_ = conn.WriteMessage(websocket.BinaryMessage, eventPacket([]byte(`{"type":"text_delta","thread_id":"thread-a","last_event_id":"event-1","payload":{"delta":"x"}}`)))
			time.Sleep(50 * time.Millisecond)
			_ = conn.Close()
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.BinaryMessage, eventPacket([]byte(`{"type":"connected","payload":{}}`)))
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var wrapper struct{ Payload struct{ Payload string } }
			if json.Unmarshal(frame, &wrapper) != nil {
				continue
			}
			data, _ := base64.StdEncoding.DecodeString(wrapper.Payload.Payload)
			var event capturedSessionEvent
			if json.Unmarshal(data, &event) == nil {
				frames <- event
			}
		}
	}))
	t.Cleanup(server.Close)
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	first, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	session := newChatSession(&generation{ctx: context.Background()}, "fixture", "outpost", "name", "working")
	session.conn = first
	session.actor = "actor"
	session.ready = true
	session.dial = func(context.Context, pluginapi.ExecutorRequest, *credential, string, string, string, *bool, hostCallback, oauthTransport) (*websocket.Conn, *pluginabi.Error) {
		conn, _, dialErr := websocket.DefaultDialer.Dial(wsURL, nil)
		if dialErr != nil {
			return nil, &pluginabi.Error{Code: pluginabi.ErrorCodeTransientTransport, Message: dialErr.Error(), Retryable: true, HTTPStatus: 502}
		}
		return conn, nil
	}
	waiter, failure := session.openTurn("thread-a")
	if failure != nil {
		t.Fatal(failure.Message)
	}
	go session.readLoop(first)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := waiter.read(ctx, session); err != nil {
		t.Fatal(err)
	}
	seenConnect, seenResume := false, false
	for !seenConnect || !seenResume {
		select {
		case event := <-frames:
			if event.Type == "session_connect" && event.Payload["session_id"] == "thread-a" {
				if event.Payload["last_event_id"] != "event-1" {
					t.Fatalf("last_event_id = %v", event.Payload["last_event_id"])
				}
				seenConnect = true
			}
			if event.Type == "stream_resume" && event.Payload["session_id"] == "thread-a" {
				seenResume = true
			}
		case <-ctx.Done():
			t.Fatalf("reconnect frames missing: connect=%v resume=%v", seenConnect, seenResume)
		}
	}
}

type capturedSessionEvent struct {
	Type    string         `json:"type"`
	Payload map[string]any `json:"payload"`
}

func TestSessionSubscribeCarriesSessionAndLastEventID(t *testing.T) {
	received := make(chan capturedSessionEvent, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, frame, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		var wrapper struct{ Payload struct{ Payload string } }
		if json.Unmarshal(frame, &wrapper) != nil {
			t.Error("invalid wrapper")
			return
		}
		data, _ := base64.StdEncoding.DecodeString(wrapper.Payload.Payload)
		var event capturedSessionEvent
		if json.Unmarshal(data, &event) != nil {
			t.Error("invalid event")
			return
		}
		received <- event
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	session := newChatSession(&generation{ctx: context.Background()}, "fixture", "outpost", "name", "working")
	session.conn = conn
	session.actor = "actor"
	session.lastEventID["thread-a"] = "event-42"
	if err := session.subscribe("thread-a"); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-received:
		if event.Type != "session_connect" {
			t.Fatalf("event type = %q", event.Type)
		}
		if event.Payload["session_id"] != "thread-a" || event.Payload["last_event_id"] != "event-42" {
			t.Fatalf("unexpected payload: %#v", event.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscribe frame not received")
	}
}

func TestSessionDispatchTracksLastEventID(t *testing.T) {
	session, _, frames := newSessionFixture(t)
	waiter, failure := session.openTurn("thread-a")
	if failure != nil {
		t.Fatal(failure.Message)
	}
	frames <- []byte(`{"type":"text_delta","thread_id":"thread-a","last_event_id":"event-7","payload":{"delta":"x"}}`)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := waiter.read(ctx, session); err != nil {
		t.Fatal(err)
	}
	session.mu.Lock()
	got := session.lastEventID["thread-a"]
	session.mu.Unlock()
	if got != "event-7" {
		t.Fatalf("last event id = %q", got)
	}
}

func newSessionFixture(t *testing.T) (*chatSession, *websocket.Conn, chan []byte) {
	t.Helper()
	frames := make(chan []byte, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for frame := range frames {
			if err := conn.WriteMessage(websocket.BinaryMessage, eventPacket(frame)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	g := &generation{ctx: context.Background()}
	session := newChatSession(g, "fixture", "", "", "fixture")
	session.conn = conn
	session.ready = true
	go session.readLoop(conn)
	t.Cleanup(func() { session.fail(context.Canceled) })
	return session, conn, frames
}

func TestSessionRoutesConcurrentThreads(t *testing.T) {
	session, _, frames := newSessionFixture(t)
	waiterA, failure := session.openTurn("thread-a")
	if failure != nil {
		t.Fatal(failure.Message)
	}
	waiterB, failure := session.openTurn("thread-b")
	if failure != nil {
		t.Fatal(failure.Message)
	}
	frames <- []byte(`{"type":"text_delta","thread_id":"thread-a","payload":{"delta":"a"}}`)
	frames <- []byte(`{"type":"text_delta","thread_id":"thread-b","payload":{"delta":"b"}}`)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	firstA, err := waiterA.read(ctx, session)
	if err != nil || !strings.Contains(string(firstA), `"thread-a"`) {
		t.Fatalf("thread A got %q err=%v", firstA, err)
	}
	firstB, err := waiterB.read(ctx, session)
	if err != nil || !strings.Contains(string(firstB), `"thread-b"`) {
		t.Fatalf("thread B got %q err=%v", firstB, err)
	}
}

func TestSessionStaleTerminalGuard(t *testing.T) {
	session, _, frames := newSessionFixture(t)
	first, failure := session.openTurn("thread-a")
	if failure != nil {
		t.Fatal(failure.Message)
	}
	session.closeTurn("thread-a", first)

	second, failure := session.openTurn("thread-a")
	if failure != nil {
		t.Fatal(failure.Message)
	}
	frames <- []byte(`{"type":"message_complete","thread_id":"thread-a","payload":{}}`)
	frames <- []byte(`{"type":"text_delta","thread_id":"thread-a","payload":{"delta":"fresh"}}`)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	data, err := second.read(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"text_delta"`) {
		t.Fatalf("stale terminal event leaked through: %s", data)
	}
}
