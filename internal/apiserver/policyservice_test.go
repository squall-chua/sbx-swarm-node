package apiserver

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/squall-chua/sbx-swarm-node/internal/audit"
	sbxv1 "github.com/squall-chua/sbx-swarm-node/internal/gen/sbxswarm/v1"
	"github.com/squall-chua/sbx-swarm-node/internal/ids"
	"github.com/squall-chua/sbx-swarm-node/internal/sandbox"
	"github.com/squall-chua/sbx-swarm-node/internal/store"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func buildPolicySvcMgr(t *testing.T) (*PolicyService, *audit.Log, *sandbox.Manager) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "n.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	fake := sandbox.NewFake()
	mgr := sandbox.NewManager("node1", fake, st, ids.NewGen("node1"))
	a := audit.New(st, func() int64 { return 1 })
	svc := NewPolicyService(mgr, a)
	return svc, a, mgr
}

func buildPolicySvc(t *testing.T) (*PolicyService, *audit.Log) {
	t.Helper()
	svc, a, _ := buildPolicySvcMgr(t)
	return svc, a
}

func TestPolicyService_SetSecretDoesNotLeakValue(t *testing.T) {
	svc, a := buildPolicySvc(t)
	ctx := context.Background()

	// scope="" = node-global; no sandbox resolution needed.
	_, err := svc.SetSecret(ctx, &sbxv1.SetSecretRequest{Scope: "", Host: "api.x", Env: "TOKEN", Value: "shh-secret"})
	require.NoError(t, err)

	resp, err := svc.ListSecrets(ctx, &sbxv1.ScopeRequest{Scope: ""})
	require.NoError(t, err)
	require.Len(t, resp.Custom, 1)
	require.Equal(t, "api.x", resp.Custom[0].Host)
	require.Equal(t, "TOKEN", resp.Custom[0].Env)
	// SecretMsg has no value field by design; verify env is the env name, not the secret value.
	require.NotEqual(t, "shh-secret", resp.Custom[0].Env)

	// audit record must reference host only — never the value.
	entries, err := a.List()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "secret.set", entries[0].Action)
	require.Equal(t, "api.x", entries[0].Target)
	require.NotEqual(t, "shh-secret", entries[0].Target)
}

func TestPolicyService_SetSecretRequiresHost(t *testing.T) {
	svc, a := buildPolicySvc(t)
	ctx := context.Background()

	_, err := svc.SetSecret(ctx, &sbxv1.SetSecretRequest{Scope: "", Host: "", Env: "TOKEN", Value: "shh-secret"})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "a hostless custom secret must be refused: %v", err)

	resp, err := svc.ListSecrets(ctx, &sbxv1.ScopeRequest{Scope: ""})
	require.NoError(t, err)
	require.Empty(t, resp.Custom, "a refused secret must not reach the backend")
	entries, err := a.List()
	require.NoError(t, err)
	require.Empty(t, entries, "a request refused before any work writes no audit entry")
}

func TestPolicyService_SetSecretRefusesShortValue(t *testing.T) {
	svc, a := buildPolicySvc(t)
	ctx := context.Background()

	_, err := svc.SetSecret(ctx, &sbxv1.SetSecretRequest{Scope: "", Host: "api.x", Env: "TOKEN", Value: "1234567"})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "sbx v0.55.0 refuses values under 8 characters: %v", err)

	resp, err := svc.ListSecrets(ctx, &sbxv1.ScopeRequest{Scope: ""})
	require.NoError(t, err)
	require.Empty(t, resp.Custom, "a refused secret must not reach the backend")
	entries, err := a.List()
	require.NoError(t, err)
	require.Empty(t, entries, "a request refused before any work writes no audit entry")
}

func TestPolicyService_SetPolicyWritesAudit(t *testing.T) {
	svc, a := buildPolicySvc(t)
	ctx := context.Background()

	_, err := svc.SetPolicy(ctx, &sbxv1.SetPolicyRequest{Scope: "", Decision: "deny", Host: "evil.example"})
	require.NoError(t, err)

	entries, err := a.List()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "policy.deny", entries[0].Action)
	require.Equal(t, "evil.example", entries[0].Target)
}

func TestPolicyService_CheckPolicy(t *testing.T) {
	svc, a := buildPolicySvc(t)
	ctx := context.Background()

	// Nothing configured: default deny, and the response says why.
	got, err := svc.CheckPolicy(ctx, &sbxv1.CheckPolicyRequest{Scope: "", Target: "api.example.com"})
	require.NoError(t, err)
	require.False(t, got.Allowed)
	require.Equal(t, "implicit", got.DenyKind)
	require.NotEmpty(t, got.Reason)

	// After an allow rule the same target is authorized, naming the rule.
	_, err = svc.SetPolicy(ctx, &sbxv1.SetPolicyRequest{Scope: "", Decision: "allow", Host: "api.example.com"})
	require.NoError(t, err)
	got, err = svc.CheckPolicy(ctx, &sbxv1.CheckPolicyRequest{Scope: "", Target: "api.example.com:443"})
	require.NoError(t, err)
	require.True(t, got.Allowed)
	require.Equal(t, "api.example.com", got.Rule)

	// A check is read-only: only the SetPolicy above is audited.
	entries, err := a.List()
	require.NoError(t, err)
	require.Len(t, entries, 1)

	_, err = svc.CheckPolicy(ctx, &sbxv1.CheckPolicyRequest{Scope: "", Target: ""})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestPolicyService_AuditActorFromGRPCPrincipal(t *testing.T) {
	svc, a := buildPolicySvc(t)
	// Context carrying the gRPC principal as the authn interceptor attaches it.
	ctx := context.WithValue(context.Background(), principalCtxKey{}, principal{userRole: "admin"})

	_, err := svc.SetPolicy(ctx, &sbxv1.SetPolicyRequest{Scope: "", Decision: "deny", Host: "evil.example"})
	require.NoError(t, err)
	_, err = svc.SetSecret(ctx, &sbxv1.SetSecretRequest{Scope: "", Host: "api.x", Env: "TOKEN", Value: "shh-secret"})
	require.NoError(t, err)

	entries, err := a.List()
	require.NoError(t, err)
	require.Len(t, entries, 2)
	for _, e := range entries {
		require.Equal(t, "admin", e.Actor, "audit must attribute the gRPC principal, action=%s", e.Action)
	}
}

func TestPolicyService_DeleteStoredSecretAudits(t *testing.T) {
	svc, a := buildPolicySvc(t)
	ctx := context.Background()

	// node-global delete (sentinel -> ""); the fake stored-remove is a no-op.
	_, err := svc.DeleteStoredSecret(ctx, &sbxv1.DeleteStoredSecretRequest{Scope: nodeGlobalScope, Name: "openai"})
	require.NoError(t, err)

	// Regression: a stored secret's scope is a raw daemon sandbox name (e.g. set via
	// the CLI) that the swarm does NOT track. It must pass through verbatim, not 404
	// via mgr.Resolve — the original DeleteStoredSecret bug.
	_, err = svc.DeleteStoredSecret(ctx, &sbxv1.DeleteStoredSecretRequest{Scope: "my-sandbox", Name: "ghcr.io"})
	require.NoError(t, err)

	// audit: two successful removes, name-only target, action secret.remove_stored.
	entries, err := a.List()
	require.NoError(t, err)
	require.Len(t, entries, 2)
	for _, e := range entries {
		require.Equal(t, "secret.remove_stored", e.Action)
	}
	require.Equal(t, "openai", entries[0].Target)
	require.Equal(t, "ghcr.io", entries[1].Target)
}

func TestPolicyService_PerSandboxScope(t *testing.T) {
	svc, _, mgr := buildPolicySvcMgr(t)
	ctx := context.Background()

	// Create a real sandbox so scopeName -> mgr.Resolve succeeds for its id.
	rec, err := mgr.Create(ctx, sandbox.CreateSpec{})
	require.NoError(t, err)
	id := rec.ID

	// (a) per-sandbox SetSecret/SetPolicy succeed (exercises Resolve).
	_, err = svc.SetSecret(ctx, &sbxv1.SetSecretRequest{Scope: id, Host: "api.x", Env: "TOKEN", Value: "shh-secret"})
	require.NoError(t, err)
	_, err = svc.SetPolicy(ctx, &sbxv1.SetPolicyRequest{Scope: id, Decision: "deny", Host: "evil.example"})
	require.NoError(t, err)

	// (b) ListSecrets on the per-sandbox path returns host/env but NO value.
	resp, err := svc.ListSecrets(ctx, &sbxv1.ScopeRequest{Scope: id})
	require.NoError(t, err)
	require.Len(t, resp.Custom, 1)
	require.Equal(t, "api.x", resp.Custom[0].Host)
	require.Equal(t, "TOKEN", resp.Custom[0].Env)
	require.NotEqual(t, "shh-secret", resp.Custom[0].Env)

	// (c) an unknown sandbox id resolves to NotFound (not Internal).
	_, err = svc.ListSecrets(ctx, &sbxv1.ScopeRequest{Scope: "does-not-exist"})
	require.Error(t, err)
	require.Equal(t, codes.NotFound, status.Code(err))
}
