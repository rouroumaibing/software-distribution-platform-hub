package main

// agentOpPayloadAssembler builds the wire payload for a queued agent op at
// claim time (coordination-design §2.6 目标态): the Runner pulls the payload
// via the HTTP claim track, so assembly happens when the Runner asks, not
// when the op is created — a payload that cannot be assembled (dangling env /
// credential) leaves the op queued and is retried by later claim rounds.
//
// Assembly rules (UNIMPLEMENTED-MODULES-PLAN §16.5 steelman, amended 2026-10-08
// by INSTALL-UPGRADE-EXECUTOR-DESIGN):
//   - Namespace comes from the op's environment, so the Runner's op Job lands
//     where the operator scoped the environment.
//   - Kubeconfig is attached only for kubeconfig-access environments: the
//     Runner is the direct-connect executor and legitimately needs the
//     cluster access the hub deliberately does not have (hub 无 client-go)。
//     The credential is decrypted here (codec) and shipped over the
//     authenticated claim/WS transport — the documented trust boundary.
//   - exec and upgrade are claimable; install stays queued — it completes by
//     enroll 对账 (first connection of the target's runner with a matching
//     enroll token), not by delivery.

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	credcodec "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/codec"
	credrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/repository"
	envmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/models"
	envrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/repository"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

type agentOpPayloadAssembler struct {
	envRepo  *envrepo.EnvironmentRepository
	credRepo *credrepo.CredentialRepository
}

// BuildPayload satisfies targetsvc.OpPayloadAssembler: it renders the op
// ledger row into the AgentOpDispatchPayload the Runner's agentops handler
// consumes (identical shape on the WS push track and the HTTP claim track).
func (a *agentOpPayloadAssembler) BuildPayload(op *targetmodels.AgentOp) ([]byte, error) {
	p, err := a.buildPayload(op)
	if err != nil {
		return nil, err
	}
	return json.Marshal(p)
}

func (a *agentOpPayloadAssembler) buildPayload(op *targetmodels.AgentOp) (*runnerapi.AgentOpDispatchPayload, error) {
	p := &runnerapi.AgentOpDispatchPayload{
		OpID:     op.ID.String(),
		TargetID: op.TargetID.String(),
		OpType:   op.OpType,
		Detail:   op.Detail,
	}
	if op.EnvID == nil {
		return p, nil
	}
	p.EnvID = op.EnvID.String()
	env, err := a.envRepo.GetByID(*op.EnvID)
	if err != nil {
		return nil, fmt.Errorf("resolve environment: %w", err)
	}
	p.Namespace = env.Namespace
	if env.Access != envmodels.EnvAccessKubeconfig {
		// agent access: the Runner executes inside its own cluster with
		// in-cluster credentials — nothing to hand over.
		return p, nil
	}
	if env.AccessConfig.KubeCredRef == "" {
		return nil, fmt.Errorf("kubeconfig-access env %s has no KubeCredRef", env.ID)
	}
	credID, err := uuid.Parse(env.AccessConfig.KubeCredRef)
	if err != nil {
		return nil, fmt.Errorf("bad KubeCredRef %q: %w", env.AccessConfig.KubeCredRef, err)
	}
	cred, err := a.credRepo.GetByID(credID)
	if err != nil {
		return nil, fmt.Errorf("resolve credential %s: %w", credID, err)
	}
	plain, err := credcodec.Decrypt(cred.Value)
	if err != nil {
		return nil, fmt.Errorf("decrypt credential %s: %w", credID, err)
	}
	p.Kubeconfig = []byte(plain)
	return p, nil
}
