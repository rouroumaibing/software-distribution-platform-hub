// Package gateway implements the Hub side of the Hub-Spoke long connection:
// a WebSocket server that accepts Runner Agents, authenticates them, tracks
// which target each connection belongs to, dispatches PipelineRunSpecs down
// to the right target, and routes status / log / heartbeat messages back up
// into the hub (e.g. to keep pipeline_runs / task_runs history in sync).
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/metrics"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/service"
)

// ErrNoRunner is returned by Dispatch when the target has no live
// connection, so the caller can surface a clear "no runner connected" error.
var ErrNoRunner = errors.New("gateway: no runner connected for target")

// StatusHandler is invoked for every status_update relayed from a Runner.
// targetID is the resolved hub-side UUID; payload is the decoded
// StatusUpdatePayload.
type StatusHandler func(ctx context.Context, targetID uuid.UUID, payload *runnerapi.StatusUpdatePayload)

// LogHandler is invoked for every log_chunk relayed from a Runner.
// targetID is the authenticated identity of the WS connection — log chunks
// are attributed to the connection's target, never to the payload's
// self-reported TargetID (which carries the target name and is advisory).
type LogHandler func(ctx context.Context, targetID uuid.UUID, payload *runnerapi.LogChunkPayload)

// AgentOpStatusHandler is invoked for every agent_op_status relayed from a
// Runner (§9.5 / §9.9 op lifecycle reports).
type AgentOpStatusHandler func(ctx context.Context, targetID uuid.UUID, payload *runnerapi.AgentOpStatusPayload)

// AgentOpLogHandler is invoked for every agent_op_log relayed from a Runner.
type AgentOpLogHandler func(ctx context.Context, targetID uuid.UUID, payload *runnerapi.AgentOpLogPayload)

// ConnectHandler is invoked once a Runner has registered and been marked
// online, so the caller can redeliver any work enqueued while the target was
// offline (e.g. pending dispatch jobs).
type ConnectHandler func(ctx context.Context, targetID uuid.UUID)

// AgentInfoHandler is invoked for the one-shot agent_info identity frame the
// Runner sends right after every (re)connect (RUNNER-REFLUX-SPEC §5).
// targetID is the connection-resolved UUID — authoritative; a payload
// TargetName mismatch is audited and the frame ignored (anti-spoofing).
type AgentInfoHandler func(ctx context.Context, targetID uuid.UUID, payload *runnerapi.AgentInfoPayload)

// WSIdentityMode selects how ServeWS resolves the Runner identity from the
// Bearer header. Auto keeps the detection order for compatibility (enroll
// token before per-target credential); the other modes require one specific
// identity source. The historical shared-gateway-token mode is removed —
// per-target credentials issued via enroll-token are the only machine
// identity on the wire (RUNNER-ENROLL-ONLY-2026-12-16).
type WSIdentityMode string

const (
	WSIdentityAuto      WSIdentityMode = "auto"
	WSIdentityEnroll    WSIdentityMode = "enroll"
	WSIdentityPerTarget WSIdentityMode = "per-target"
)

// HubServer accepts Runner WebSocket connections and multiplexes dispatch /
// inbound messages across them, keyed by target UUID.
type HubServer struct {
	targetSvc    *service.TargetService
	identityMode WSIdentityMode

	upgrader websocket.Upgrader

	mu       sync.RWMutex
	conns    map[uuid.UUID]*websocket.Conn
	statusH  StatusHandler
	logH     LogHandler
	claimH   ClaimHandler
	connectH ConnectHandler
	// agent op lifecycle reports (§9.5 / §9.9, UNIMPLEMENTED-MODULES-PLAN §16.5)
	opStatusH AgentOpStatusHandler
	opLogH    AgentOpLogHandler
	// identity frame (RUNNER-REFLUX-SPEC §5)
	agentInfoH AgentInfoHandler
	// targetNames tracks each connection's resolved target name so the
	// per-target connection gauge can be cleared on disconnect.
	targetNames map[uuid.UUID]string
}

// New constructs a HubServer with auto identity detection.
func New(targetSvc *service.TargetService) *HubServer {
	return NewWithIdentityMode(targetSvc, WSIdentityAuto)
}

// NewWithIdentityMode constructs a HubServer with an explicit identity source.
// An empty mode is treated as auto.
func NewWithIdentityMode(targetSvc *service.TargetService, mode WSIdentityMode) *HubServer {
	if mode == "" {
		mode = WSIdentityAuto
	}
	return &HubServer{
		targetSvc:    targetSvc,
		identityMode: mode,
		upgrader: websocket.Upgrader{
			// Runners dial from inside managed clusters; restricting origin
			// is moot for a non-browser WS client, so we accept all. Tighten
			// with mTLS / network policy in production.
			CheckOrigin: func(r *http.Request) bool { return true },
		},
		conns:       make(map[uuid.UUID]*websocket.Conn),
		targetNames: make(map[uuid.UUID]string),
	}
}

// SetIdentityMode overrides the identity source. Unknown modes fall back to
// auto so a typo cannot lock out legitimate runners.
func (h *HubServer) SetIdentityMode(mode WSIdentityMode) {
	switch mode {
	case WSIdentityAuto, WSIdentityEnroll, WSIdentityPerTarget:
		h.identityMode = mode
	default:
		h.identityMode = WSIdentityAuto
	}
}

// SetStatusHandler registers the callback for Runner status updates.
func (h *HubServer) SetStatusHandler(fn StatusHandler) { h.statusH = fn }

// SetLogHandler registers the callback for Runner log chunks.
func (h *HubServer) SetLogHandler(fn LogHandler) { h.logH = fn }

// SetConnectHandler registers the callback invoked when a Runner connects.
func (h *HubServer) SetConnectHandler(fn ConnectHandler) { h.connectH = fn }

// SetAgentOpStatusHandler registers the callback for Runner op status reports.
func (h *HubServer) SetAgentOpStatusHandler(fn AgentOpStatusHandler) { h.opStatusH = fn }

// SetAgentOpLogHandler registers the callback for Runner op log chunks.
func (h *HubServer) SetAgentOpLogHandler(fn AgentOpLogHandler) { h.opLogH = fn }

// SetAgentInfoHandler registers the callback for the runner identity frame
// (RUNNER-REFLUX-SPEC §5: agent_version → targets table + upgrade 对账).
func (h *HubServer) SetAgentInfoHandler(fn AgentInfoHandler) { h.agentInfoH = fn }

// ServeWS is the gin handler mounted at the gateway path. It authenticates
// the Runner, registers the connection, marks the target online, then reads
// messages until the connection drops.
//
// 双态鉴权（RUNNER-ENROLL-ONLY-2026-12-16）：
//
//	① Bearer == 未消费、未过期的一次性 enroll token → 原子消费，换发
//	   per-target 凭据并经 101 响应头 X-SDP-Runner-Credential 返回；
//	② Bearer == 某目标的 per-target 凭据 → 服务端反查目标行，身份源 = token，
//	   X-Target-Name 降级为一致性断言（ADR-0001 ⚠️ 自报身份收口）。
//	   命中轮换宽限列（credential_prev）同样放行，但握手后立即补推新凭据。
//
// per-target 凭据是唯一的机器身份：不提供共享 token 或匿名接入。
func (h *HubServer) ServeWS(c *gin.Context) {
	token := extractBearer(c.GetHeader("Authorization"))
	targetName := c.GetHeader("X-Target-Name")

	switch h.identityMode {
	case WSIdentityEnroll:
		tg, cred, err := h.targetSvc.ConsumeEnrollToken(token, targetName)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid enroll token"})
			return
		}
		applog.Infof("gateway: WS identity=enroll target=%s mode=%s", tg.Name, h.identityMode)
		h.serveTarget(c, tg, http.Header{"X-SDP-Runner-Credential": {cred}}, false)
	case WSIdentityPerTarget:
		tg, err := h.targetSvc.GetByCredential(token)
		if err != nil || (targetName != "" && targetName != tg.Name) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid target credential"})
			return
		}
		applog.Infof("gateway: WS identity=per-target target=%s mode=%s", tg.Name, h.identityMode)
		h.serveTarget(c, tg, nil, false)
	default: // auto: detection order, with the resolved category logged.
		if tg, cred, err := h.targetSvc.ConsumeEnrollToken(token, targetName); err == nil {
			applog.Infof("gateway: WS identity=enroll target=%s mode=auto", tg.Name)
			h.serveTarget(c, tg, http.Header{"X-SDP-Runner-Credential": {cred}}, false)
			return
		}
		tg, grace, err := h.targetSvc.GetByCredentialGrace(token)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid gateway token"})
			return
		}
		if targetName != "" && targetName != tg.Name {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "target name does not match credential"})
			return
		}
		applog.Infof("gateway: WS identity=per-target target=%s mode=auto grace=%t", tg.Name, grace)
		h.serveTarget(c, tg, nil, grace)
	}
}

// serveTarget performs the upgrade and runs the connection lifecycle shared
// by both auth states. respHeader, when non-nil, rides the 101 response
// (gorilla copies it into the handshake reply) — the enroll-token state uses
// it to hand the Runner its per-target credential. needsRotation marks a
// grace-column dial: the runner authenticated with its previous credential,
// so the freshest one is re-pushed immediately after the upgrade.
func (h *HubServer) serveTarget(c *gin.Context, tg *models.Target, respHeader http.Header, needsRotation bool) {
	ws, err := h.upgrader.Upgrade(c.Writer, c.Request, respHeader)
	if err != nil {
		applog.Infof("gateway: upgrade failed for target %s: %v", tg.Name, err)
		return
	}

	h.register(tg.ID, ws)
	h.setGauge(tg.Name, tg.ID, true)
	if h.connectH != nil {
		h.connectH(c.Request.Context(), tg.ID)
	}
	defer func() {
		h.unregister(tg.ID, ws)
		h.setGauge(tg.Name, tg.ID, false)
	}()

	if needsRotation {
		// The runner is one rotation behind (its credential lives in the
		// grace column): re-push the newest value before anything else, so a
		// dropped rotation frame self-heals on the very next dial.
		h.rotateTarget(tg.ID)
	}

	if err := h.targetSvc.Heartbeat(tg.ID, true); err != nil {
		applog.Infof("gateway: mark online failed for target %s: %v", tg.Name, err)
	}

	applog.Infof("gateway: target %s connected", tg.Name)
	h.readLoop(c.Request.Context(), tg.ID, ws)
	applog.Infof("gateway: target %s disconnected", tg.Name)
}

func (h *HubServer) register(targetID uuid.UUID, ws *websocket.Conn) {
	h.mu.Lock()
	h.conns[targetID] = ws
	h.mu.Unlock()
}

// setGauge records the connection's target name and publishes the per-target
// online gauge (ALERTING-RULES-DESIGN §2.1: RunnerOffline 的数据源)。
func (h *HubServer) setGauge(targetName string, targetID uuid.UUID, online bool) {
	h.mu.Lock()
	if online {
		h.targetNames[targetID] = targetName
	} else {
		delete(h.targetNames, targetID)
	}
	h.mu.Unlock()
	metrics.SetGatewayConnectedTargets(targetName, online)
}

// unregister 移除连接。同一目标的新旧连接在滚动重启时会短暂并存：
// 旧连接的 readLoop 退出时绝不能把新连接的注册项一并删掉，否则会出现
// "心跳还在收、但 Dispatch 查不到连接"（或把派发写进已死的旧连接）。
// 因此这里只在自己仍是注册项时才删除。
func (h *HubServer) unregister(targetID uuid.UUID, ws *websocket.Conn) {
	h.mu.Lock()
	owned := h.conns[targetID] == ws
	if owned {
		delete(h.conns, targetID)
	}
	h.mu.Unlock()
	if owned {
		_ = h.targetSvc.Heartbeat(targetID, false)
	}
}

// NotifyJobs sends the lightweight "work is waiting" signal (§2.6 target
// state) to the Runner managing targetID. It carries no payload: the actual
// job specs live in dispatch_jobs (shared PG) and are pulled by the Runner
// via POST {gateway path}/claims. Losing this frame is harmless by design —
// the Runner's claim poller bounds the extra delay — so ErrNoRunner here
// means "signal skipped", never "delivery failed"; the connection registry
// no longer participates in delivery correctness, only in latency.
func (h *HubServer) NotifyJobs(ctx context.Context, targetID uuid.UUID) error {
	h.mu.RLock()
	ws, ok := h.conns[targetID]
	h.mu.RUnlock()
	if !ok {
		return ErrNoRunner
	}
	return ws.WriteJSON(runnerapi.Message{Type: runnerapi.MessageNotifyJobs})
}

// HasLocalConn reports whether THIS instance holds the live WebSocket
// connection for a target. The connection registry is per-pod state: with the
// hub deployed as multiple replicas behind one Service, a notify attempt from
// a replica that does not hold the connection always yields ErrNoRunner. The
// pending-delivery pump uses this to let only the connection-owning replica
// emit the notify signal, so the other replicas skip without touching the
// database. Since the §2.6 target-state switch this gates LATENCY only —
// job delivery correctness rides the HTTP claim path against the shared PG.
func (h *HubServer) HasLocalConn(targetID uuid.UUID) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.conns[targetID]
	return ok
}

func (h *HubServer) readLoop(ctx context.Context, targetID uuid.UUID, ws *websocket.Conn) {
	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			// Normal on clean disconnect; log at debug level in production.
			applog.Infof("gateway: target %s read error: %v", targetID, err)
			return
		}
		var msg runnerapi.Message
		if err := json.Unmarshal(data, &msg); err != nil {
			applog.Infof("gateway: target %s bad frame: %v", targetID, err)
			continue
		}
		switch msg.Type {
		case runnerapi.MessageStatusUpdate:
			var p runnerapi.StatusUpdatePayload
			if err := json.Unmarshal(msg.Payload, &p); err != nil {
				applog.Infof("gateway: status payload decode failed: %v", err)
				continue
			}
			if h.statusH != nil {
				h.statusH(ctx, targetID, &p)
			}
		case runnerapi.MessageLogChunk:
			var p runnerapi.LogChunkPayload
			if err := json.Unmarshal(msg.Payload, &p); err != nil {
				applog.Infof("gateway: log payload decode failed: %v", err)
				continue
			}
			if h.logH != nil {
				h.logH(ctx, targetID, &p)
			}
		case runnerapi.MessageHeartbeat:
			_ = h.targetSvc.Heartbeat(targetID, true)
		case runnerapi.MessageAgentOpStatus:
			var p runnerapi.AgentOpStatusPayload
			if err := json.Unmarshal(msg.Payload, &p); err != nil {
				applog.Infof("gateway: agent op status decode failed: %v", err)
				continue
			}
			if h.opStatusH != nil {
				h.opStatusH(ctx, targetID, &p)
			}
		case runnerapi.MessageAgentOpLog:
			var p runnerapi.AgentOpLogPayload
			if err := json.Unmarshal(msg.Payload, &p); err != nil {
				applog.Infof("gateway: agent op log decode failed: %v", err)
				continue
			}
			if h.opLogH != nil {
				h.opLogH(ctx, targetID, &p)
			}
		case runnerapi.MessageAgentInfo:
			var p runnerapi.AgentInfoPayload
			if err := json.Unmarshal(msg.Payload, &p); err != nil {
				applog.Infof("gateway: agent info decode failed: %v", err)
				continue
			}
			if h.agentInfoH != nil {
				h.agentInfoH(ctx, targetID, &p)
			}
		case runnerapi.MessageCredentialAck:
			var p runnerapi.CredentialAckPayload
			if err := json.Unmarshal(msg.Payload, &p); err != nil {
				applog.Infof("gateway: credential ack decode failed: %v", err)
				continue
			}
			// ClearPrevCredential pairs the ack fingerprint against the parked
			// grace value itself, so a stale ack for an older rotation is a
			// no-op rather than a premature grace-window close.
			if err := h.targetSvc.ClearPrevCredential(targetID, p.Fingerprint); err != nil {
				applog.Infof("gateway: clear credential grace for %s failed: %v", targetID, err)
			}
		default:
			applog.Infof("gateway: target %s unhandled message type %q", targetID, msg.Type)
		}
	}
}

// RunCredentialRotation pushes a freshly minted per-target credential to
// every live connection on interval until ctx is cancelled. interval <= 0
// disables the sweep (dev / local). The swap itself is atomic in the
// repository (previous value parked in credential_prev), so a runner that
// misses the frame simply authenticates against the grace column on its next
// dial and receives the newest value again (RUNNER-ENROLL-ONLY-2026-12-16 §1).
func (h *HubServer) RunCredentialRotation(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		applog.Infof("gateway: credential rotation disabled (interval <= 0)")
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.mu.RLock()
			ids := make([]uuid.UUID, 0, len(h.conns))
			for id := range h.conns {
				ids = append(ids, id)
			}
			h.mu.RUnlock()
			for _, id := range ids {
				h.rotateTarget(id)
			}
		}
	}
}

// rotateTarget mints and pushes one credential rotation over the target's
// live connection. Delivery is best effort: the grace column guarantees the
// runner reconnects with a still-valid credential even when this frame is
// lost, and the next rotation sweep retries.
func (h *HubServer) rotateTarget(targetID uuid.UUID) {
	cred, fp, err := h.targetSvc.RotateCredential(targetID)
	if err != nil {
		applog.Infof("gateway: credential rotation for %s failed: %v", targetID, err)
		return
	}
	h.mu.RLock()
	ws, ok := h.conns[targetID]
	h.mu.RUnlock()
	if !ok {
		// Connection dropped between the sweep snapshot and the swap; the
		// parked grace value still authenticates the runner on its next dial.
		return
	}
	frame := runnerapi.Message{Type: runnerapi.MessageCredentialRotate}
	if frame.Payload, err = json.Marshal(runnerapi.CredentialRotatePayload{Credential: cred, Fingerprint: fp}); err != nil {
		applog.Infof("gateway: rotation payload marshal failed for %s: %v", targetID, err)
		return
	}
	if err := ws.WriteJSON(frame); err != nil {
		applog.Infof("gateway: rotation frame send to %s failed: %v", targetID, err)
		return
	}
	applog.Infof("gateway: credential rotated for target %s (fingerprint=%s)", targetID, fp)
}

func extractBearer(header string) string {
	if header == "" {
		return ""
	}
	if strings.HasPrefix(header, "Bearer ") {
		return header[len("Bearer "):]
	}
	return header
}
