package handler

import (
	"strings"
	"testing"
)

// reHasClusters must carry the (?m) flag, so a kubeconfig
// whose "clusters:" key was not preceded only by whitespace (i.e. any real
// kubeconfig with apiVersion/kind/current-context above it) was reported as
// missing the clusters section.
func TestParseKubeconfig_ClustersAnywhere(t *testing.T) {
	raw := `apiVersion: v1
kind: Config
current-context: kind-sdp-dev
clusters:
- name: c1
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: kind-sdp-dev
  context:
    cluster: c1
    user: u1
users:
- name: u1
  user:
    token: abc
`
	res := parseKubeconfig(raw)
	if res.Server != "https://127.0.0.1:6443" {
		t.Errorf("server = %q, want https://127.0.0.1:6443", res.Server)
	}
	if res.CurrentContext != "kind-sdp-dev" {
		t.Errorf("currentContext = %q, want kind-sdp-dev", res.CurrentContext)
	}
	if res.AuthMethod != "token" {
		t.Errorf("authMethod = %q, want token", res.AuthMethod)
	}
	for _, e := range res.Errors {
		if e == "不是合法 kubeconfig：缺少 clusters 段" {
			t.Errorf("clusters section present but reported missing; errors = %v", res.Errors)
		}
	}
}

func TestParseKubeconfig_RejectsExecCredential(t *testing.T) {
	raw := `apiVersion: v1
kind: Config
clusters:
- name: c1
  cluster:
    server: https://127.0.0.1:6443
users:
- name: u1
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: my-plugin
`
	res := parseKubeconfig(raw)
	found := false
	for _, e := range res.Errors {
		if strings.Contains(e, "平台不支持 exec") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected exec-credential rejection error, got %v", res.Errors)
	}
}

func TestParseKubeconfig_MissingClustersReported(t *testing.T) {
	res := parseKubeconfig("apiVersion: v1\nkind: Config\n")
	found := false
	for _, e := range res.Errors {
		if e == "不是合法 kubeconfig：缺少 clusters 段" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected missing-clusters error, got %v", res.Errors)
	}
}

// A loopback server address parses fine but is unreachable from inside the
// exec Job (127.0.0.1 is the pod itself). The parser must surface this as a
// warning — not an error, because kind and other in-pod setups legitimately
// use it — so the operator sees the risk before a pipeline run fails with
// "couldn't get version/kind".
func TestParseKubeconfig_LoopbackServerWarns(t *testing.T) {
	raw := `apiVersion: v1
kind: Config
clusters:
- name: c1
  cluster:
    server: https://127.0.0.1:50043
users:
- name: u1
  user:
    token: abc
`
	res := parseKubeconfig(raw)
	if len(res.Warnings) == 0 {
		t.Fatalf("loopback server 应产生 warning，得到 none; errors=%v", res.Errors)
	}
	if !strings.Contains(res.Warnings[0], "loopback") {
		t.Fatalf("warning 应说明 loopback 风险，得到 %q", res.Warnings[0])
	}
	for _, e := range res.Errors {
		if strings.Contains(e, "loopback") {
			t.Fatalf("loopback 不应进 errors（会阻断合法 kind 场景），得到 %q", e)
		}
	}
}

func TestParseKubeconfig_NonLoopbackServerHasNoWarning(t *testing.T) {
	raw := `apiVersion: v1
kind: Config
clusters:
- name: c1
  cluster:
    server: https://kubernetes.default.svc
users:
- name: u1
  user:
    token: abc
`
	res := parseKubeconfig(raw)
	if len(res.Warnings) != 0 {
		t.Fatalf("非 loopback server 不应有 warning，得到 %v", res.Warnings)
	}
}

// client-go parses the server URL case-insensitively and accepts http as
// well as https; a trailing dot on localhost is the FQDN spelling of the
// same name. Every spelling must be recognised, otherwise a kubeconfig
// that will fail in-pod slips through with no warning.
func TestParseKubeconfig_LoopbackSpellingVariants(t *testing.T) {
	cases := []struct {
		name   string
		server string
		want   bool
	}{
		{"http scheme", "http://127.0.0.1:6443", true},
		{"uppercase host", "https://LOCALHOST:6443", true},
		{"localhost trailing dot", "https://localhost.:6443", true},
		{"ipv6 loopback", "https://[::1]:6443", true},
		{"no port", "https://localhost", true},
		{"non-loopback", "https://10.0.0.1:6443", false},
		{"loopback-looking suffix", "https://notlocalhost:6443", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := "apiVersion: v1\nkind: Config\nclusters:\n- name: c1\n  cluster:\n    server: " + tc.server + "\nusers:\n- name: u1\n  user:\n    token: abc\n"
			res := parseKubeconfig(raw)
			if got := len(res.Warnings) > 0; got != tc.want {
				t.Errorf("server %q: warning=%v, want %v (warnings=%v)", tc.server, got, tc.want, res.Warnings)
			}
		})
	}
}
