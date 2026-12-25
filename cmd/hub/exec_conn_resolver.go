package main

// execConnResolver assembles the decrypted, memory-only connection material
// an execution Job needs to reach its target (RUNNER-INHUB design §3.4.2,
// ruling 5). It mirrors agentOpPayloadAssembler: resolution happens at launch
// time, not enqueue time — a dangling credential leaves the row queued and
// the executor's retry budget eventually retires it as dead.
//
// Resolution rules:
//   - kubernetes: target.CredentialRef (kubeconfig credential) wins; a
//     kubeconfig-access environment (run.EnvironmentID) is the fallback.
//   - vm: host inventory comes from the environment's sshTargets; the
//     environment-level sshSecretRef (or the first host's secretRef) backs
//     them; the target's own CredentialRef covers targets without an
//     environment row.
//   - CA: EXEC_CA_FILE (platform CA, sdp-ca) becomes the trust anchor the
//     container uses for the https callback.

import (
	"context"
	"fmt"
	"os"

	"github.com/google/uuid"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/config"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/executor"

	credcodec "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/codec"
	credmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/models"
	credrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/repository"
	envmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/models"
	envrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/repository"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
	targetsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/service"
)

type execConnResolver struct {
	targets   *targetsvc.TargetService
	envRepo   *envrepo.EnvironmentRepository
	credRepo  *credrepo.CredentialRepository
	runs      *runrepo.PipelineRunRepository
	caContent []byte
}

func newExecConnResolver(cfg *config.Config, targets *targetsvc.TargetService, envRepo *envrepo.EnvironmentRepository,
	credRepo *credrepo.CredentialRepository, runs *runrepo.PipelineRunRepository) *execConnResolver {
	r := &execConnResolver{targets: targets, envRepo: envRepo, credRepo: credRepo, runs: runs}
	if cfg.ExecCAFile != "" {
		b, err := os.ReadFile(cfg.ExecCAFile)
		if err != nil {
			// Fail loud at startup rather than per Job: with an empty CA the
			// exec pod falls back to the system pool and every https callback
			// to a self-signed gateway dies with x509: unknown authority.
			applog.Fatalf("hub: EXEC_CA_FILE %s unreadable: %v", cfg.ExecCAFile, err)
		}
		if len(b) == 0 {
			applog.Fatalf("hub: EXEC_CA_FILE %s is empty", cfg.ExecCAFile)
		}
		r.caContent = b
	} else {
		applog.Warnf("hub: EXEC_CA_FILE not set — exec Jobs will get an empty ca.crt and trust only the system CA pool for callbacks")
	}
	return r
}

// ResolveConn satisfies executor.ConnResolver.
func (r *execConnResolver) ResolveConn(_ context.Context, job runmodels.DispatchJob) (executor.TargetConn, error) {
	tg, err := r.targets.Get(job.TargetID)
	if err != nil {
		return executor.TargetConn{}, fmt.Errorf("resolve target %s: %w", job.TargetID, err)
	}
	switch job.ExecKind {
	case runmodels.ExecKindKubernetes:
		return r.resolveKubernetes(tg, job)
	case runmodels.ExecKindVM:
		return r.resolveVM(tg, job)
	default:
		return executor.TargetConn{}, fmt.Errorf("unknown exec kind %q", job.ExecKind)
	}
}

func (r *execConnResolver) resolveKubernetes(tg *targetmodels.Target, job runmodels.DispatchJob) (executor.TargetConn, error) {
	conn := executor.TargetConn{CA: r.caContent}
	credRef := ""
	if tg.CredentialRef != nil {
		credRef = *tg.CredentialRef
	}
	if credRef == "" {
		env, err := r.envForRun(job.PipelineRunID)
		if err != nil {
			return conn, fmt.Errorf("kubernetes target %s has no credentialRef and no environment fallback: %w", tg.ID, err)
		}
		credRef = env.AccessConfig.KubeCredRef
	}
	if credRef == "" {
		return conn, fmt.Errorf("kubernetes target %s: no kubeconfig credential reference", tg.ID)
	}
	plain, _, err := r.credential(credRef)
	if err != nil {
		return conn, err
	}
	conn.KubeConfig = []byte(plain)
	return conn, nil
}

func (r *execConnResolver) resolveVM(tg *targetmodels.Target, job runmodels.DispatchJob) (executor.TargetConn, error) {
	conn := executor.TargetConn{CA: r.caContent}
	targetCred := ""
	if tg.CredentialRef != nil {
		targetCred = *tg.CredentialRef
	}
	env, envErr := r.envForRun(job.PipelineRunID)
	if envErr != nil && targetCred == "" {
		return conn, fmt.Errorf("vm target %s has no credentialRef and no environment fallback: %w", tg.ID, envErr)
	}

	var credRef string
	var hosts []executor.SSHHost
	if env != nil {
		for _, e := range env.AccessConfig.SSHTargets {
			port := e.Port
			if port == 0 {
				port = 22
			}
			hosts = append(hosts, executor.SSHHost{Host: e.Host, Port: port, User: e.User})
		}
		// Per-host secretRef wins over the environment-level sshSecretRef;
		// single-credential targets keep the target-level ref.
		credRef = env.AccessConfig.SSHSecretRef
		if len(env.AccessConfig.SSHTargets) > 0 && env.AccessConfig.SSHTargets[0].SecretRef != "" {
			credRef = env.AccessConfig.SSHTargets[0].SecretRef
		}
	}
	if credRef == "" {
		credRef = targetCred
	}
	if credRef != "" {
		plain, credType, err := r.credential(credRef)
		if err != nil {
			return conn, err
		}
		// Material must follow the credential's declared type: writing a password
		// into SSHKey hands the container a PEM it can never parse, and the target
		// fails every run with the same "registered but unusable" symptom as having
		// no credential at all (console#29 / hub#113 follow-up).
		switch credType {
		case credmodels.CredTypeSSHPassword:
			conn.SSHPassword = plain
		case credmodels.CredTypeSSHKey:
			conn.SSHKey = []byte(plain)
		default:
			return conn, fmt.Errorf("vm target %s: credential %s has type %q, want ssh-key or ssh-password", tg.ID, credRef, credType)
		}
	}
	if len(hosts) > 0 {
		conn.SSHHosts = hosts
	}
	if len(conn.SSHHosts) == 0 {
		return conn, fmt.Errorf("vm target %s: no ssh host inventory resolved", tg.ID)
	}
	if conn.SSHKey == nil && conn.SSHPassword == "" {
		return conn, fmt.Errorf("vm target %s: no key or password material resolved", tg.ID)
	}
	return conn, nil
}

func (r *execConnResolver) envForRun(runID uuid.UUID) (*envmodels.Environment, error) {
	run, err := r.runs.GetByID(runID)
	if err != nil {
		return nil, fmt.Errorf("resolve run: %w", err)
	}
	if run.EnvironmentID == nil {
		return nil, fmt.Errorf("run %s has no environment reference", runID)
	}
	env, err := r.envRepo.GetByID(*run.EnvironmentID)
	if err != nil {
		return nil, fmt.Errorf("resolve environment: %w", err)
	}
	return env, nil
}

// credential resolves a credential reference to its decrypted plaintext
// together with its declared type, so callers can place the material in the
// protocol field that matches (key vs password) instead of guessing.
func (r *execConnResolver) credential(ref string) (string, string, error) {
	id, err := uuid.Parse(ref)
	if err != nil {
		return "", "", fmt.Errorf("bad credential ref %q: %w", ref, err)
	}
	cred, err := r.credRepo.GetByID(id)
	if err != nil {
		return "", "", fmt.Errorf("resolve credential %s: %w", ref, err)
	}
	plain, err := credcodec.Decrypt(cred.Value)
	if err != nil {
		return "", "", fmt.Errorf("decrypt credential %s: %w", ref, err)
	}
	return plain, cred.Type, nil
}
