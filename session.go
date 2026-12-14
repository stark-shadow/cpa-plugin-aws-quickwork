package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	sessionAckTimeout    = 8 * time.Second
	sessionConnectLimit  = 30 * time.Second
	sessionPingInterval  = 25 * time.Second
	sessionWaiterBuffer  = 2048
	sessionStaleTerminal = 1500 * time.Millisecond
)

var sessionTerminalEvents = map[string]bool{
	"text_complete":    true,
	"message_complete": true,
	"turn_completed":   true,
	"turn_ended":       true,
	"stream_ended":     true,
	"chat_complete":    true,
	"turn_aborted":     true,
}

var sessionActivityEvents = map[string]bool{
	"message_start":    true,
	"text_delta":       true,
	"thinking_delta":   true,
	"tool_start":       true,
	"tool_arguments":   true,
	"tool_progress":    true,
	"tool_call":        true,
	"tool_call_update": true,
	"tool_complete":    true,
}

type sessionWaiter struct {
	ch     chan []byte
	mu     sync.Mutex
	err    error
	closed bool
	guard  bool
}

func newSessionWaiter(guard bool) *sessionWaiter {
	return &sessionWaiter{ch: make(chan []byte, sessionWaiterBuffer), guard: guard}
}

func (w *sessionWaiter) push(data []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	select {
	case w.ch <- data:
	default:
		w.closeLocked(errors.New("QuickWork session event queue overflow"))
	}
}

func (w *sessionWaiter) accept(data []byte) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false
	}
	if !w.guard {
		return true
	}
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &probe) != nil {
		return true
	}
	if sessionTerminalEvents[probe.Type] {
		return false
	}
	if sessionActivityEvents[probe.Type] {
		w.guard = false
	}
	return true
}

func (w *sessionWaiter) fail(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closeLocked(err)
}

func (w *sessionWaiter) closeLocked(err error) {
	if w.closed {
		return
	}
	w.closed = true
	w.err = err
	close(w.ch)
}

func (w *sessionWaiter) read(ctx context.Context, _ *chatSession) ([]byte, error) {
	select {
	case data, ok := <-w.ch:
		if !ok {
			w.mu.Lock()
			err := w.err
			w.mu.Unlock()
			if err == nil {
				err = errors.New("QuickWork session closed")
			}
			return nil, err
		}
		return data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type chatSession struct {
	g                *generation
	key              string
	outpostID        string
	outpostName      string
	workingSessionID string

	connectMu     sync.Mutex
	mu            sync.Mutex
	conn          *websocket.Conn
	waiters       map[string]*sessionWaiter
	lastEnd       map[string]time.Time
	lastEventID   map[string]string
	lastFrameID   map[string]string
	lastFrameHash map[string][32]byte
	subscribed    map[string]bool
	ready         bool
	ackErr        *pluginabi.Error
	closed        bool
	actor         string
	saved         credential
	req           pluginapi.ExecutorRequest
	proxyRaw      string
	host          hostCallback
	transport     oauthTransport
	dial          sessionDialFunc

	heartbeatInterval time.Duration
	writeMu           sync.Mutex
	done              chan struct{}
	once              sync.Once
}

type sessionDialFunc func(context.Context, pluginapi.ExecutorRequest, *credential, string, string, string, *bool, hostCallback, oauthTransport) (*websocket.Conn, *pluginabi.Error)

func newChatSession(g *generation, key, outpostID, outpostName, workingSessionID string) *chatSession {
	if strings.TrimSpace(workingSessionID) == "" {
		workingSessionID = uid()
	}
	return &chatSession{
		g:                 g,
		key:               key,
		outpostID:         outpostID,
		outpostName:       outpostName,
		workingSessionID:  workingSessionID,
		waiters:           make(map[string]*sessionWaiter),
		lastEnd:           make(map[string]time.Time),
		lastEventID:       make(map[string]string),
		lastFrameID:       make(map[string]string),
		lastFrameHash:     make(map[string][32]byte),
		subscribed:        make(map[string]bool),
		heartbeatInterval: sessionPingInterval,
		done:              make(chan struct{}),
	}
}

func sessionKey(req pluginapi.ExecutorRequest, saved credential, outpostID string) string {
	account := credentialAWSAccountID(saved)
	if account == "" {
		account = req.AuthID
	}
	return account + "|" + req.AuthID + "|" + saved.Tenant + "|" + outpostID
}

func (g *generation) acquireChatSession(ctx context.Context, req pluginapi.ExecutorRequest, saved *credential, proxyRaw, outpostID, outpostName, workingSessionID string, alreadyRefreshed *bool, host hostCallback, transport oauthTransport) (*chatSession, *pluginabi.Error) {
	key := fmt.Sprintf("%s|%x", sessionKey(req, *saved, outpostID), sha256.Sum256([]byte(proxyRaw)))
	g.sessionMu.Lock()
	if g.wsSessions == nil {
		g.wsSessions = make(map[string]*chatSession)
	}
	session := g.wsSessions[key]
	if session == nil || session.isClosed() {
		session = newChatSession(g, key, outpostID, outpostName, workingSessionID)
		g.wsSessions[key] = session
	}
	g.sessionMu.Unlock()

	if failure := session.ensureConnected(ctx, req, saved, proxyRaw, alreadyRefreshed, host, transport); failure != nil {
		g.dropChatSession(session)
		return nil, failure
	}
	return session, nil
}

func (g *generation) dropChatSession(session *chatSession) {
	if session == nil {
		return
	}
	g.sessionMu.Lock()
	if g.wsSessions[session.key] == session {
		delete(g.wsSessions, session.key)
	}
	g.sessionMu.Unlock()
	session.fail(errors.New("QuickWork session retired"))
}

func (g *generation) closeChatSessions() {
	g.sessionMu.Lock()
	sessions := make([]*chatSession, 0, len(g.wsSessions))
	for _, session := range g.wsSessions {
		sessions = append(sessions, session)
	}
	g.wsSessions = nil
	g.sessionMu.Unlock()
	for _, session := range sessions {
		session.fail(errors.New("QuickWork session closed"))
	}
}

func (s *chatSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *chatSession) ensureConnected(ctx context.Context, req pluginapi.ExecutorRequest, saved *credential, proxyRaw string, alreadyRefreshed *bool, host hostCallback, transport oauthTransport) *pluginabi.Error {
	s.connectMu.Lock()
	defer s.connectMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return &pluginabi.Error{Code: pluginabi.ErrorCodeTransientTransport, Message: "QuickWork session was closed during connection", Retryable: true, HTTPStatus: 502}
	}
	req.Payload, req.OriginalRequest, req.Headers, req.Query = nil, nil, nil, nil
	if s.ready {
		s.req, s.saved, s.host, s.transport = req, *saved, host, transport
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	dialCtx, cancel := context.WithTimeout(ctx, sessionConnectLimit)
	defer cancel()
	conn, failure := s.g.dialChatWithRefresh(dialCtx, req, saved, proxyRaw, s.outpostID, s.workingSessionID, alreadyRefreshed, host, transport)
	if failure != nil {
		return failure
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return pluginabi.NewError("unavailable", "QuickWork session retired", 503)
	}
	s.conn = conn
	s.ready = false
	s.ackErr = nil
	s.actor = saved.Actor
	s.saved = *saved
	s.req = req
	s.proxyRaw = proxyRaw
	s.host = host
	s.transport = transport
	s.mu.Unlock()

	go s.readLoop(conn)

	if err := s.sendHandshake(conn, saved.Actor); err != nil {
		s.fail(errors.New("QuickWork session handshake failed"))
		return &pluginabi.Error{Code: "upstream_unavailable", Message: "Could not establish QuickWork chat session", Retryable: true, HTTPStatus: 502}
	}

	deadline := time.Now().Add(sessionAckTimeout)
	for {
		s.mu.Lock()
		ready := s.ready
		ackErr := s.ackErr
		closed := s.closed
		s.mu.Unlock()
		if ackErr != nil {
			return ackErr
		}
		if closed {
			return &pluginabi.Error{Code: pluginabi.ErrorCodeTransientTransport, Message: "QuickWork WebSocket connection failed", Retryable: true, HTTPStatus: 502}
		}
		if ready {
			return nil
		}
		if time.Now().After(deadline) {
			s.mu.Lock()
			s.ready = true
			s.mu.Unlock()
			return nil
		}
		select {
		case <-ctx.Done():
			return &pluginabi.Error{Code: pluginabi.ErrorCodeTransientTransport, Message: "QuickWork WebSocket connection cancelled", Retryable: true, HTTPStatus: 502}
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (s *chatSession) sendHandshake(conn *websocket.Conn, actor string) error {
	if sendEvent(&s.writeMu, conn, "session_connect", map[string]any{
		"actor_id":               actor,
		"surfaceType":            surfaceType,
		"appVersion":             appVersion,
		"outpostId":              s.outpostID,
		"invokingOutpostId":      s.outpostID,
		"invokingOutpostName":    s.outpostName,
		"working_session_id":     s.workingSessionID,
		"external_agent_sign_in": 1,
		"recents_promotion":      1,
	}) != nil {
		return errors.New("QuickWork session handshake failed")
	}
	return sendEvent(&s.writeMu, conn, "federate_status", map[string]any{})
}

func (s *chatSession) subscribe(threadID string) error {
	s.mu.Lock()
	if s.subscribed[threadID] {
		s.mu.Unlock()
		return nil
	}
	lastEventID := s.lastEventID[threadID]
	actor := s.actor
	conn := s.conn
	closed := s.closed
	s.mu.Unlock()
	if closed || conn == nil {
		return errors.New("QuickWork session is not connected")
	}
	payload := map[string]any{
		"session_id":             threadID,
		"focus_only":             false,
		"actor_id":               actor,
		"surfaceType":            surfaceType,
		"appVersion":             appVersion,
		"outpostId":              s.outpostID,
		"invokingOutpostId":      s.outpostID,
		"invokingOutpostName":    s.outpostName,
		"working_session_id":     s.workingSessionID,
		"external_agent_sign_in": 1,
		"recents_promotion":      1,
	}
	if lastEventID != "" {
		payload["last_event_id"] = lastEventID
	}
	if err := sendEvent(&s.writeMu, conn, "session_connect", payload); err != nil {
		return err
	}
	s.mu.Lock()
	s.subscribed[threadID] = true
	s.mu.Unlock()
	return nil
}

func (s *chatSession) pingLoop(ctx context.Context, conn *websocket.Conn) {
	interval := s.heartbeatInterval
	if interval <= 0 {
		interval = sessionPingInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-s.g.ctx.Done():
			s.fail(errors.New("QuickWork session stopped"))
			return
		case <-ticker.C:
			s.mu.Lock()
			current := s.conn == conn && !s.closed
			ready := s.ready
			s.mu.Unlock()
			if !current || ctx.Err() != nil {
				return
			}
			s.writeMu.Lock()
			err := conn.WriteControl(websocket.PingMessage, []byte("ping"), time.Now().Add(5*time.Second))
			s.writeMu.Unlock()
			if err != nil {
				slog.Debug("QuickWork heartbeat write failed", "frame", "websocket_ping")
				_ = conn.Close()
				return
			}
			// QuickWork counts application frames separately from WebSocket control
			// frames. Send one app ping per ready connection, not per active turn.
			if ready && ctx.Err() == nil {
				if err := sendEvent(&s.writeMu, conn, "ping", map[string]any{"timestamp": time.Now().UnixMilli()}); err != nil {
					slog.Debug("QuickWork heartbeat write failed", "frame", "quickwork_ping")
					_ = conn.Close() // The read loop owns reconnect and stream resume.
					return
				}
			}
		}
	}
}

func (s *chatSession) readLoop(conn *websocket.Conn) {
	heartbeatCtx, stopHeartbeat := context.WithCancel(context.Background())
	defer stopHeartbeat()
	go s.pingLoop(heartbeatCtx, conn)
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			stopHeartbeat() // Retire this socket's heartbeat before redialing.
			if s.tryReconnect(conn) {
				return
			}
			s.fail(errors.New("QuickWork stream ended before completion"))
			return
		}
		events, decodeErr := aidpOutput(frame)
		for _, data := range events {
			s.dispatch(data, conn)
		}
		if decodeErr != nil {
			s.fail(decodeErr)
			return
		}
	}
}

func (s *chatSession) tryReconnect(old *websocket.Conn) bool {
	s.connectMu.Lock()
	defer s.connectMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	if s.conn != old {
		s.mu.Unlock()
		return true
	}
	if len(s.waiters) == 0 {
		s.mu.Unlock()
		return false
	}
	req := s.req
	saved := s.saved
	proxyRaw := s.proxyRaw
	host := s.host
	transport := s.transport
	actor := s.actor
	s.mu.Unlock()
	_ = old.Close()

	for attempt := 0; attempt < 2; attempt++ {
		if s.g.ctx.Err() != nil {
			return false
		}
		dialCtx, cancel := context.WithTimeout(s.g.ctx, sessionConnectLimit)
		refreshed := false
		dial := s.dial
		if dial == nil {
			dial = s.g.dialChatWithRefresh
		}
		next, failure := dial(dialCtx, req, &saved, proxyRaw, s.outpostID, s.workingSessionID, &refreshed, host, transport)
		cancel()
		if failure != nil {
			if !failure.Retryable || failure.HTTPStatus == 429 || failure.HTTPStatus == 401 || failure.HTTPStatus == 403 || attempt > 0 {
				s.fail(failure)
				return true
			}
			select {
			case <-s.g.ctx.Done():
				return false
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		s.mu.Lock()
		if s.closed || len(s.waiters) == 0 {
			s.mu.Unlock()
			_ = next.Close()
			return false
		}
		s.conn = next
		s.saved = saved
		s.actor = actor
		s.ready = false
		s.ackErr = nil
		s.subscribed = make(map[string]bool)
		s.mu.Unlock()
		go s.readLoop(next)
		if err := s.sendHandshake(next, actor); err != nil {
			_ = next.Close()
			continue
		}
		deadline := time.Now().Add(sessionAckTimeout)
		for time.Now().Before(deadline) {
			s.mu.Lock()
			ready, closed := s.ready, s.closed
			s.mu.Unlock()
			if ready || closed {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		s.mu.Lock()
		if s.closed || s.ackErr != nil {
			s.mu.Unlock()
			return false
		}
		s.ready = true
		threads := make([]string, 0, len(s.waiters))
		for threadID := range s.waiters {
			threads = append(threads, threadID)
		}
		s.mu.Unlock()
		for _, threadID := range threads {
			if err := s.subscribe(threadID); err != nil {
				return false
			}
			if err := s.send("stream_resume", map[string]any{"session_id": threadID}); err != nil {
				return false
			}
		}
		return true
	}
	return false
}

func (s *chatSession) dispatch(data []byte, conn *websocket.Conn) {
	var envelope struct {
		Type        string          `json:"type"`
		ThreadID    string          `json:"thread_id"`
		SessionID   string          `json:"session_id"`
		LastEventID string          `json:"last_event_id"`
		EventID     string          `json:"event_id"`
		Payload     json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return
	}
	if envelope.Type == "pong" {
		return
	}
	if envelope.Type == "status" {
		var payload struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(envelope.Payload, &payload) == nil && payload.Status == "pong" {
			return // A connection acknowledgment is not thread progress or a resume cursor.
		}
	}
	threadID := strings.TrimSpace(envelope.ThreadID)
	sessionID := strings.TrimSpace(envelope.SessionID)
	lastEventID := strings.TrimSpace(envelope.LastEventID)
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(envelope.EventID)
	}
	if len(envelope.Payload) > 0 && envelope.Payload[0] == '{' && (threadID == "" || lastEventID == "" || envelope.EventID == "") {
		var payload struct {
			ThreadID    string `json:"thread_id"`
			SessionID   string `json:"session_id"`
			LastEventID string `json:"last_event_id"`
			EventID     string `json:"event_id"`
		}
		if json.Unmarshal(envelope.Payload, &payload) == nil {
			if threadID == "" {
				threadID = strings.TrimSpace(payload.ThreadID)
			}
			if envelope.EventID == "" {
				envelope.EventID = strings.TrimSpace(payload.EventID)
			}
			if sessionID == "" {
				sessionID = strings.TrimSpace(payload.SessionID)
			}
			if lastEventID == "" {
				lastEventID = strings.TrimSpace(payload.LastEventID)
			}
			if lastEventID == "" {
				lastEventID = strings.TrimSpace(payload.EventID)
			}
		}
	}
	if threadID == "" {
		threadID = sessionID
	}
	s.mu.Lock()
	if s.closed || s.conn != conn {
		s.mu.Unlock()
		return
	}
	if threadID != "" && s.waiters[threadID] != nil {
		if envelope.EventID != "" {
			digest := sha256.Sum256(data)
			if s.lastFrameID[threadID] == envelope.EventID && s.lastFrameHash[threadID] == digest {
				s.mu.Unlock()
				return
			}
			s.lastFrameID[threadID] = envelope.EventID
			s.lastFrameHash[threadID] = digest
		}
		if lastEventID != "" {
			s.lastEventID[threadID] = lastEventID
		}
	}
	s.mu.Unlock()
	switch envelope.Type {
	case "ping":
		s.writeMu.Lock()
		_ = conn.WriteControl(websocket.PongMessage, []byte("pong"), time.Now().Add(3*time.Second))
		s.writeMu.Unlock()
		return
	case "session_established", "connected":
		s.mu.Lock()
		s.ready = true
		s.mu.Unlock()
		return
	case "error", "session_error", "stream_error", "turn_failed":
		if threadID == "" {
			var event chatEvent
			_ = json.Unmarshal(data, &event)
			failure := classifyChatEvent(event)
			s.mu.Lock()
			if !s.ready {
				s.ackErr = failure
			}
			s.mu.Unlock()
			s.fail(failure)
			return
		}
	}
	s.route(threadID, data)
}

func (s *chatSession) route(threadID string, data []byte) {
	s.mu.Lock()
	waiter := s.waiters[threadID]
	if threadID == "" && len(s.waiters) == 1 {
		for _, active := range s.waiters {
			waiter = active
		}
	}
	s.mu.Unlock()
	if waiter != nil && waiter.accept(data) {
		waiter.push(data)
	}
}

func (s *chatSession) openTurn(threadID string) (*sessionWaiter, *pluginabi.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.ready {
		return nil, &pluginabi.Error{Code: pluginabi.ErrorCodeTransientTransport, Message: "QuickWork session is not connected", Retryable: true, HTTPStatus: 502}
	}
	if s.waiters[threadID] != nil {
		return nil, &pluginabi.Error{Code: pluginabi.ErrorCodeTransientRateLimit, Message: "QuickWork thread already has an active turn", Retryable: true, HTTPStatus: 429}
	}
	guard := false
	if ended, ok := s.lastEnd[threadID]; ok && time.Since(ended) < sessionStaleTerminal {
		guard = true
	}
	waiter := newSessionWaiter(guard)
	s.waiters[threadID] = waiter
	return waiter, nil
}

func (s *chatSession) closeTurn(threadID string, waiter *sessionWaiter) {
	s.mu.Lock()
	if s.waiters[threadID] == waiter {
		delete(s.waiters, threadID)
		s.lastEnd[threadID] = time.Now()
		if len(s.lastEnd) > 256 {
			for retired, ended := range s.lastEnd {
				if s.waiters[retired] == nil && time.Since(ended) > sessionStaleTerminal {
					delete(s.lastEnd, retired)
					delete(s.lastEventID, retired)
					delete(s.lastFrameID, retired)
					delete(s.lastFrameHash, retired)
					delete(s.subscribed, retired)
				}
			}
		}
	}
	s.mu.Unlock()
	waiter.fail(io.EOF)
}

func (s *chatSession) send(kind string, payload map[string]any) error {
	s.mu.Lock()
	conn := s.conn
	closed := s.closed
	s.mu.Unlock()
	if closed || conn == nil {
		return errors.New("QuickWork session is not connected")
	}
	return sendEvent(&s.writeMu, conn, kind, payload)
}

func (s *chatSession) fail(err error) {
	s.once.Do(func() {
		s.mu.Lock()
		s.closed = true
		conn := s.conn
		waiters := make([]*sessionWaiter, 0, len(s.waiters))
		for _, waiter := range s.waiters {
			waiters = append(waiters, waiter)
		}
		s.waiters = make(map[string]*sessionWaiter)
		s.mu.Unlock()
		close(s.done)
		if conn != nil {
			_ = conn.Close()
		}
		for _, waiter := range waiters {
			waiter.fail(err)
		}
	})
}
