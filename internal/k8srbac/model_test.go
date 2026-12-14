package k8srbac

import (
	"encoding/hex"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

func TestVerbsFor(t *testing.T) {
	got := VerbsFor([]string{ResPods}, []string{OpQuery})
	if len(got) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(got))
	}
	rule := got[0]
	wantVerbs := map[string]bool{"get": true, "list": true, "watch": true}
	if len(rule.Verbs) != len(wantVerbs) {
		t.Fatalf("expected verbs %v, got %v", wantVerbs, rule.Verbs)
	}
	for _, v := range rule.Verbs {
		if !wantVerbs[v] {
			t.Errorf("unexpected verb %q", v)
		}
	}
	if rule.Resources[0] != "pods" {
		t.Errorf("expected resource pods, got %v", rule.Resources)
	}

	// manage 含全部动词；services 类含 core（services/endpoints）与
	// networking.k8s.io（ingresses）两组。
	got = VerbsFor([]string{ResServices}, []string{OpManage})
	if len(got) != 2 {
		t.Fatalf("expected 2 rules (core + networking), got %d", len(got))
	}
	wantManage := map[string]bool{"create": true, "update": true, "patch": true, "delete": true, "deletecollection": true}
	if len(got[0].Verbs) != len(wantManage) {
		t.Fatalf("expected manage verbs %v, got %v", wantManage, got[0].Verbs)
	}
	if got[0].APIGroups[0] != "" || len(got[0].Resources) != 2 {
		t.Errorf("core rule = %+v, want services+endpoints", got[0])
	}
	if got[1].APIGroups[0] != "networking.k8s.io" || len(got[1].Resources) != 1 || got[1].Resources[0] != "ingresses" {
		t.Errorf("networking rule = %+v, want ingresses", got[1])
	}

	// 空输入 → 无规则。
	if r := VerbsFor(nil, []string{OpQuery}); r != nil {
		t.Errorf("expected nil for empty resources, got %v", r)
	}
}

func TestRoleTemplate(t *testing.T) {
	cases := []struct {
		role    string
		classes []string
		ops     []string
		check   func(t *testing.T, rules []rbacv1.PolicyRule)
	}{
		{RoleAdmin, nil, nil, func(t *testing.T, r []rbacv1.PolicyRule) {
			if len(r) != 2 {
				t.Errorf("admin: expected 2 rules, got %d", len(r))
			}
		}},
		{RoleReadonly, nil, nil, func(t *testing.T, r []rbacv1.PolicyRule) {
			if r[0].Verbs[0] != "get" {
				t.Errorf("readonly: expected get, got %v", r[0].Verbs)
			}
			if r[0].APIGroups[0] != "*" {
				t.Errorf("readonly: expected * apiGroups, got %v", r[0].APIGroups)
			}
		}},
		{RoleCustom, []string{ResPods, ResDeployments}, []string{OpQuery, OpManage}, func(t *testing.T, r []rbacv1.PolicyRule) {
			// 每个资源的 API group 一条规则：pods → core（""），工作负载 → apps。
			if len(r) != 2 {
				t.Fatalf("custom: expected 2 rules (core + apps), got %d: %+v", len(r), r)
			}
			if r[0].APIGroups[0] != "" || len(r[0].Resources) != 1 || r[0].Resources[0] != "pods" {
				t.Errorf("custom: core rule = %+v, want pods only", r[0])
			}
			if r[1].APIGroups[0] != "apps" || len(r[1].Resources) != 6 {
				t.Errorf("custom: apps rule = %+v, want 6 workload kinds", r[1])
			}
			if len(r[0].Verbs) != 8 || len(r[1].Verbs) != 8 {
				t.Errorf("custom: expected 8 verbs per rule, got %+v", r)
			}
		}},
		// 全部落在 core 组的资源必须合成一条 core 规则（ResServices 含
		// ingresses，见 TestVerbsFor；这里只用纯 core 类）。
		{RoleCustom, []string{ResPods, ResConfigmapsSecrets, ResNamespaces}, []string{OpQuery}, func(t *testing.T, r []rbacv1.PolicyRule) {
			if len(r) != 1 || r[0].APIGroups[0] != "" {
				t.Fatalf("core resources must stay in one core rule, got %+v", r)
			}
			if len(r[0].Resources) != 6 { // pods, configmaps, secrets, namespaces, limitranges, resourcequotas
				t.Errorf("core resources = %v, want 6", r[0].Resources)
			}
		}},
	}
	for _, tc := range cases {
		rules := RoleTemplate(tc.role, tc.classes, tc.ops)
		if rules == nil {
			t.Fatalf("%s: nil rules", tc.role)
		}
		tc.check(t, rules)
	}

	// 未知角色 → nil。
	if RoleTemplate("bogus", nil, nil) != nil {
		t.Errorf("unknown role should yield nil rules")
	}
}

func TestRoleOpsDevRulesGrouped(t *testing.T) {
	ops := RoleTemplate(RoleOps, nil, nil)
	var sawCore, sawApps, sawNetworking bool
	for _, r := range ops {
		switch {
		case len(r.APIGroups) == 1 && r.APIGroups[0] == "":
			sawCore = true
		case len(r.APIGroups) == 1 && r.APIGroups[0] == "apps":
			sawApps = true
		case len(r.APIGroups) == 1 && r.APIGroups[0] == "networking.k8s.io":
			sawNetworking = true
		default:
			t.Errorf("ops rule with unexpected APIGroups %v", r.APIGroups)
		}
	}
	if !sawCore || !sawApps || !sawNetworking {
		t.Errorf("ops rules must cover core/apps/networking, got %+v", ops)
	}
	dev := RoleTemplate(RoleDev, nil, nil)
	if len(dev) != 2 {
		t.Errorf("dev rules = %d, want 2 (core + apps)", len(dev))
	}
}

func TestCRBName(t *testing.T) {
	if got := CRBName("abc-123"); got != "abc-123-cert" {
		t.Errorf("CRBName = %q, want abc-123-cert", got)
	}
}

func TestK8sSubjectName(t *testing.T) {
	// User：`<subjectID>-<hash>` + UserKind。
	kind, name := K8sSubjectName(SubjectUser, "uid-1", "", "deadbeef")
	if kind != rbacv1.UserKind || name != "uid-1-deadbeef" {
		t.Errorf("user subject = (%q,%q), want (User,uid-1-deadbeef)", kind, name)
	}
	// Group：KC 组路径 + GroupKind。
	kind, name = K8sSubjectName(SubjectGroup, "gid-1", "/acme/team", "hash")
	if kind != rbacv1.GroupKind || name != "/acme/team" {
		t.Errorf("group subject = (%q,%q), want (Group,/acme/team)", kind, name)
	}
	// Org：同 Group。
	kind, name = K8sSubjectName(SubjectOrg, "oid-1", "/acme", "hash")
	if kind != rbacv1.GroupKind || name != "/acme" {
		t.Errorf("org subject = (%q,%q), want (Group,/acme)", kind, name)
	}
}

func TestGenerateHash(t *testing.T) {
	h, err := GenerateHash()
	if err != nil {
		t.Fatalf("GenerateHash error: %v", err)
	}
	if len(h) != 32 {
		t.Errorf("expected 32 hex chars, got %d (%q)", len(h), h)
	}
	if _, err := hex.DecodeString(h); err != nil {
		t.Errorf("hash not valid hex: %v", err)
	}
	h2, _ := GenerateHash()
	if h == h2 {
		t.Errorf("expected unique hashes across calls")
	}
}
