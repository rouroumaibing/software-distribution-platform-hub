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
// Bearer header. Auto keeps the historical detection order for compatibility;
// the other modes require one specific identity source.
type WSIdentityMode string

const (
	WSIdentityAuto      WSIdentityMode = "auto"
	WSIdentityShared    WSIdentityMode = "shared-token"
	WSIdentityEnroll    WSIdentityMode = "enroll"
	WSIdentityPerTarget WSIdentityMode = "per-target"
)

// HubServer accepts Runner WebSocket connections and multiplexes dispatch /
// inbound messages across them, keyed by target UUID.
type HubServer struct {
	targetSvc    *service.TargetService
	gatewayToken string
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

// New constructs a HubServer with auto identity detection (backward compatible).
func New(targetSvc *service.TargetService, gatewayToken string) *HubServer {
	return NewWithIdentityMode(targetSvc, gatewayToken, WSIdentityAuto)
}

// NewWithIdentityMode constructs a HubServer with an explicit identity source.
// An empty mode is treated as auto.
func NewWithIdentityMode(targetSvc *service.TargetService, gatewayToken string, mode WSIdentityMode) *HubServer {
	if mode == "" {
		mode = WSIdentityAuto
	}
	return &HubServer{
		targetSvc:    targetSvc,
		gatewayToken: gatewayToken,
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
	case WSIdentityAuto, WSIdentityShared, WSIdentityEnroll, WSIdentityPerTarget:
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
// 三态鉴权（STEELMAN-ADR2-LEFTOVERS §7）：
//
//	① Bearer == 共享 GATEWAY_TOKEN（或未启用 token 的 dev）→ legacy 路径，
//	   身份源 = X-Target-Name + ADR-0001 首连 auto-enroll；
//	② Bearer == 未消费、未过期的一次性 enroll token → 原子消费，换发
//	   per-target 凭据并经 101 响应头 X-SDP-Runner-Credential 返回；
//	③ Bearer == 某目标的 per-target 凭据 → 服务端反查目标行，身份源 = token，
//	   X-Target-Name 降级为一致性断言（ADR-0001 ⚠️ 自报身份收口）。
func (h *HubServer) ServeWS(c *gin.Context) {
	token := extractBearer(c.GetHeader("Authorization"))
	targetName := c.GetHeader("X-Target-Name")

	switch h.identityMode {
	case WSIdentityShared:
		if h.gatewayToken == "" || token != h.gatewayToken {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid gateway token"})
			return
		}
		applog.Infof("gateway: WS identity=shared-token target=%q mode=%s", targetName, h.identityMode)
		h.serveSelfReported(c, targetName)
	case WSIdentityEnroll:
		tg, cred, err := h.targetSvc.ConsumeEnrollToken(token, targetName)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid enroll token"})
			return
		}
		applog.Infof("gateway: WS identity=enroll target=%s mode=%s", tg.Name, h.identityMode)
		h.serveTarget(c, tg, http.Header{"X-SDP-Runner-Credential": {cred}})
	case WSIdentityPerTarget:
		tg, err := h.targetSvc.GetByCredential(token)
		if err != nil || (targetName != "" && targetName != tg.Name) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid target credential"})
			return
		}
		applog.Infof("gateway: WS identity=per-target target=%s mode=%s", tg.Name, h.identityMode)
		h.serveTarget(c, tg, nil)
	default: // auto: historical detection order, with the resolved category logged.
		if h.gatewayToken != "" && token == h.gatewayToken {
			applog.Infof("gateway: WS identity=shared-token target=%q mode=auto", targetName)
			h.serveSelfReported(c, targetName)
			return
		}
		if h.gatewayToken == "" {
			applog.Infof("gateway: WS identity=dev-no-token target=%q mode=auto", targetName)
			h.serveSelfReported(c, targetName)
			return
		}
		if tg, cred, err := h.targetSvc.ConsumeEnrollToken(token, targetName); err == nil {
			applog.Infof("gateway: WS identity=enroll target=%s mode=auto", tg.Name)
			h.serveTarget(c, tg, http.Header{"X-SDP-Runner-Credential": {cred}})
			return
		}
		tg, err := h.targetSvc.GetByCredential(token)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid gateway token"})
			return
		}
		if targetName != "" && targetName != tg.Name {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "target name does not match credential"})
			return
		}
		applog.Infof("gateway: WS identity=per-target target=%s mode=auto", tg.Name)
		h.serveTarget(c, tg, nil)
	}
}

// serveSelfReported handles the legacy identity source: X-Target-Name plus
// first-connect auto-enroll. It is shared by the auto and shared-token modes.
func (h *HubServer) serveSelfReported(c *gin.Context, targetName string) {
	if targetName == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "missing X-Target-Name"})
		return
	}
	tg, err := h.targetSvc.GetByName(targetName)
	if err != nil {
		// Bootstrap-on-first-connect (ADR-0001): a Runner presenting a valid
		// gateway token may self-enroll a not-yet-registered target by carrying
		// its registry attributes on the dial (GitLab-Runner-style enrollment).
		// Absent headers => plain 404, so a misconfigured target name still
		// fails loudly instead of silently creating a junk row.
		vendor := c.GetHeader("X-Target-Vendor")
		region := c.GetHeader("X-Target-Region")
		if vendor == "" || region == "" {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "unknown target"})
			return
		}
		tg, err = h.targetSvc.Enroll(targetName, vendor, region)
		if err != nil {
			applog.Infof("gateway: enroll target %s failed: %v", targetName, err)
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "enroll failed"})
			return
		}
		applog.Infof("gateway: target %s auto-enrolled (vendor=%s region=%s)", targetName, vendor, region)
	}
	h.serveTarget(c, tg, nil)
}

// serveTarget performs the upgrade and runs the connection lifecycle shared
// by all three auth states. respHeader, when non-nil, rides the 101 response
// (gorilla copies it into the handshake reply) — the enroll-token state uses
// it to hand the Runner its per-target credential.
func (h *HubServer) serveTarget(c *gin.Context, tg *models.Target, respHeader http.Header) {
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

// Dispatch sends an ApplyPipelineRunPayload to the Runner managing targetID.
// It returns ErrNoRunner if that target has no live connection.
func (h *HubServer) Dispatch(ctx context.Context, targetID uuid.UUID, payload *runnerapi.ApplyPipelineRunPayload) error {
	h.mu.RLock()
	ws, ok := h.conns[targetID]
	h.mu.RUnlock()
	if !ok {
		return ErrNoRunner
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	msg := runnerapi.Message{Type: runnerapi.MessageApplyPipelineRun, Payload: raw}
	return ws.WriteJSON(msg)
}

// HasLocalConn reports whether THIS instance holds the live WebSocket
// connection for a target. The connection registry is per-pod state: with the
// hub deployed as multiple replicas behind one Service, a push attempt from a
// replica that does not hold the connection always yields ErrNoRunner. The
// pending-delivery pump uses this to let only the connection-owning replica
// pick up offline-released dispatch jobs, so the other replicas skip without
// touching the database.
func (h *HubServer) HasLocalConn(targetID uuid.UUID) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.conns[targetID]
	return ok
}

// Approve sends an ApproveTaskPayload to the Runner managing targetID,
// relaying an approver's decision for a paused Approval task. It returns
// ErrNoRunner if that target has no live connection, so the caller can
// surface a clear "target offline, cannot deliver decision" error.
func (h *HubServer) Approve(ctx context.Context, targetID uuid.UUID, payload *runnerapi.ApproveTaskPayload) error {
	h.mu.RLock()
	ws, ok := h.conns[targetID]
	h.mu.RUnlock()
	if !ok {
		return ErrNoRunner
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	msg := runnerapi.Message{Type: runnerapi.MessageApproveTask, Payload: raw}
	return ws.WriteJSON(msg)
}

// RolloutControl sends a RolloutControlPayload to the Runner managing
// targetID, relaying an operator's pause/promote/rollback command for a
// Release task's Rollout. It returns ErrNoRunner if that target has no live
// connection, so the caller can surface a clear "target offline" error.
func (h *HubServer) RolloutControl(ctx context.Context, targetID uuid.UUID, payload *runnerapi.RolloutControlPayload) error {
	h.mu.RLock()
	ws, ok := h.conns[targetID]
	h.mu.RUnlock()
	if !ok {
		return ErrNoRunner
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	msg := runnerapi.Message{Type: runnerapi.MessageRolloutControl, Payload: raw}
	return ws.WriteJSON(msg)
}

// RerunTask sends a RerunTaskPayload to the Runner managing targetID, asking
// it to re-run a single task (and, on the Runner, every downstream task that
// depends on it) without re-dispatching the whole run. It returns ErrNoRunner
// if that target has no live connection, so the caller can surface a clear
// "target offline, retry on reconnect" error.
func (h *HubServer) RerunTask(ctx context.Context, targetID uuid.UUID, payload *runnerapi.RerunTaskPayload) error {
	h.mu.RLock()
	ws, ok := h.conns[targetID]
	h.mu.RUnlock()
	if !ok {
		return ErrNoRunner
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	msg := runnerapi.Message{Type: runnerapi.MessageRerunTask, Payload: raw}
	return ws.WriteJSON(msg)
}

// CancelPipelineRun sends a CancelPipelineRunPayload to the Runner managing
// targetID, asking it to stop the run: the Runner marks the PipelineRun
// Cancelled and tears down its in-flight TaskRuns. It returns ErrNoRunner if
// that target has no live connection.
func (h *HubServer) CancelPipelineRun(ctx context.Context, targetID uuid.UUID, payload *runnerapi.CancelPipelineRunPayload) error {
	h.mu.RLock()
	ws, ok := h.conns[targetID]
	h.mu.RUnlock()
	if !ok {
		return ErrNoRunner
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	msg := runnerapi.Message{Type: runnerapi.MessageCancelPipelineRun, Payload: raw}
	return ws.WriteJSON(msg)
}

// DispatchAgentOp sends an AgentOpDispatchPayload to the Runner managing
// targetID (§9.5 exec / §9.9 接入编排). It returns ErrNoRunner if that target
// has no live connection — the caller treats that as "op stays queued".
func (h *HubServer) DispatchAgentOp(ctx context.Context, targetID uuid.UUID, payload *runnerapi.AgentOpDispatchPayload) error {
	h.mu.RLock()
	ws, ok := h.conns[targetID]
	h.mu.RUnlock()
	if !ok {
		return ErrNoRunner
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	msg := runnerapi.Message{Type: runnerapi.MessageAgentOp, Payload: raw}
	return ws.WriteJSON(msg)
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
		default:
			applog.Infof("gateway: target %s unhandled message type %q", targetID, msg.Type)
		}
	}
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
