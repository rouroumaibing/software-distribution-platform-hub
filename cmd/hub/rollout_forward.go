package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/service"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// hub#120c: rollout control must reach the master replica, because that is
// the only one holding Controllers. The browser reaches the hub through the
// Envoy HTTPRoute → Service hub:8080, which load-balances across replicas,
// and the master's PodIP is not routable from outside the cluster — so the
// pre-#120c "409 + master=<ip>" hint was unactionable from a browser.
//
// Resolution: a standby that receives a control command forwards it to the
// master over the pod network (same trust model as the coordination report
// endpoint: /internal is never routed by the external gateway). The master's
// identity comes from the coordinator's instance-lock holder.
//
// TLS: the hub server certificate has no Pod-IP SAN, so the client dials the
// PodIP but sets ServerName to the certificate's DNS identity and verifies
// against the hub's own CA. No InsecureSkipVerify.

// rolloutForwardServerName is the DNS identity on the hub server cert.
const rolloutForwardServerName = "hub.sdp-workflow.svc"

// rolloutForwardTimeout bounds one forwarded command; the master applies
// it synchronously under the Controller lock, so this is generous.
const rolloutForwardTimeout = 10 * time.Second

// rolloutControlRequest is the pod-network body for a forwarded command.
// operator is resolved by the forwarding replica from its authenticated
// session and trusted by the master because /internal is pod-network-only.
type rolloutControlRequest struct {
	RunID    uuid.UUID `json:"runId"`
	TaskName string    `json:"taskName"`
	Action   string    `json:"action"`
	Operator string    `json:"operator"`
}

// podRolloutForwarder implements service.RolloutForwarder over HTTPS to the
// master PodIP.
type podRolloutForwarder struct {
	port   int
	client *http.Client
}

// newPodRolloutForwarder builds the forwarder from the hub's own CA file
// (the same secret that mounts the server cert). The returned client dials
// PodIP:port but verifies the peer as rolloutForwardServerName, so no
// InsecureSkipVerify is needed even though the cert has no Pod-IP SAN.
func newPodRolloutForwarder(caFile string, port int) (*podRolloutForwarder, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("rollout forwarder: no certificates in %s", caFile)
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			ServerName: rolloutForwardServerName,
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
		},
	}
	return &podRolloutForwarder{port: port, client: &http.Client{Timeout: rolloutForwardTimeout, Transport: tr}}, nil
}

// hubCAFile derives the CA path next to the server cert (the hub-tls secret
// mounts ca.crt / server.crt / server.key into one directory). Returns ""
// when the cert path is not set.
func hubCAFile(certFile string) string {
	if certFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(certFile), "ca.crt")
}

// ForwardRolloutControl implements service.RolloutForwarder.
func (f *podRolloutForwarder) ForwardRolloutControl(ctx context.Context, master string, runID uuid.UUID, taskName string, action runnerapi.RolloutAction, operator string) error {
	body, err := json.Marshal(rolloutControlRequest{
		RunID: runID, TaskName: taskName, Action: string(action), Operator: operator,
	})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("https://%s:%d/internal/rollout/control", master, f.port)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	// Surface the master's own error text so the operator sees the real
	// reason (e.g. "no active rollout for task …") rather than a bare status.
	var e struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&e)
	if e.Error != "" {
		return fmt.Errorf("master %s: %s", master, e.Error)
	}
	return fmt.Errorf("master %s: status %d", master, resp.StatusCode)
}

// rolloutControlHandler serves POST /internal/rollout/control on the master.
type rolloutControlHandler struct {
	svc    *service.PipelineRunService
	gate   func() bool
	hintFn func() string
}

// RegisterRoutes mounts the endpoint on the bare engine (pod-network only,
// never routed by the external gateway — same boundary as the coordination
// report endpoint).
func (h *rolloutControlHandler) RegisterRoutes(rg gin.IRouter) {
	rg.POST("/internal/rollout/control", h.handle)
}

func (h *rolloutControlHandler) handle(c *gin.Context) {
	// Only the master holds Controllers; a non-master answers 409 with the
	// current holder so the forwarding standby can follow it.
	if h.gate != nil && !h.gate() {
		master := ""
		if h.hintFn != nil {
			master = h.hintFn()
		}
		c.JSON(http.StatusConflict, gin.H{"error": "not master", "master": master})
		return
	}
	var req rolloutControlRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.RunID == uuid.Nil || req.TaskName == "" || req.Action == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "runId, taskName and action are required"})
		return
	}
	if err := h.svc.ControlRolloutOnMaster(c.Request.Context(), req.RunID, req.TaskName, runnerapi.RolloutAction(req.Action), req.Operator); err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
