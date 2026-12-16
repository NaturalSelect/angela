package permission

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNetworkPolicyViaService(t *testing.T) {
	t.Parallel()
	access := Access{Tool: "WebFetch", Action: ActionNetwork, URL: "https://docs.example/page", ViaURL: "https://proxy.example/private/path"}
	target := Rule{Action: RuleAllow, Tool: "network", Pattern: "docs.example", Mode: PatternDomain}
	service := Rule{Action: RuleAllow, Tool: "WebFetch", Pattern: "proxy.example", Mode: PatternDomain}
	askService := Rule{Action: RuleAsk, Tool: "network", Pattern: "proxy.example", Mode: PatternDomain}
	denyTarget := Rule{Action: RuleDeny, Tool: "network", Pattern: "docs.example", Mode: PatternDomain}
	denyService := Rule{Action: RuleDeny, Tool: "WebFetch", Pattern: access.ViaURL}
	for _, tc := range []struct {
		name    string
		rules   []Rule
		matched bool
		action  RuleAction
	}{
		{"only target", []Rule{target}, false, 0},
		{"only service", []Rule{service}, false, 0},
		{"both", []Rule{target, service}, true, RuleAllow},
		{"tool", []Rule{{Tool: "WebFetch", Action: RuleAllow}}, true, RuleAllow},
		{"ask service", []Rule{target, service, askService}, true, RuleAsk},
		{"deny service", []Rule{target, service, denyService}, true, RuleDeny},
		{"deny target", []Rule{target, askService, denyTarget}, true, RuleDeny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			policy := mustPolicy(t, tc.rules, nil)
			v := policy.Evaluate(access, "")
			require.Equal(t, tc.matched, v.Matched)
			require.Equal(t, tc.action, v.Action)
			require.NotContains(t, v.Reason, "private/path")
		})
	}
}

func TestViaServiceAskRequiresInteractiveApproval(t *testing.T) {
	t.Parallel()
	via := Access{Tool: "WebFetch", Action: ActionNetwork, URL: "https://docs.example", ViaURL: "https://proxy.example/private/path"}
	policy := mustPolicy(t, []Rule{{Tool: "network", Action: RuleAsk, Pattern: via.ViaURL}}, []string{"WebFetch"})
	svc := NewPermissionService(t.TempDir(), ModeManual, policy)
	svc.SetSessionUnattended("root", true)
	ctx := WithHookApproval(t.Context(), "call")
	decision := gate(ctx, svc, "root", "call", via)
	require.Equal(t, OutcomePolicyDeny, decision.Outcome)
	require.NotContains(t, decision.Reason, "private/path")
	svc.SetMode(ModeYolo)
	require.True(t, gate(ctx, svc, "root", "call", via).Allowed())
}

func TestViaGrantScope(t *testing.T) {
	t.Parallel()
	via := Access{Tool: "WebFetch", Action: ActionNetwork, URL: "https://docs.example/a", ViaURL: "https://proxy.example/a"}
	direct := via
	direct.ViaURL = ""
	for _, first := range []Access{via, direct} {
		svc := NewPermissionService(t.TempDir(), ModeManual, nil)
		svc.RegisterChild("child", "root")
		events := svc.Subscribe(t.Context())
		wait := gateAsync(t.Context(), svc, "child", "first", first)
		require.True(t, svc.GrantPersistent((<-events).Payload))
		require.True(t, wait().Allowed())
		svc.SetSessionUnattended("root", true)
		other := first
		other.URL = "https://docs.example/b"
		require.True(t, gate(t.Context(), svc, "root", "same", other).Allowed())
		for _, next := range []Access{
			direct, via,
			{Tool: via.Tool, Action: ActionNetwork, URL: via.URL, ViaURL: "https://proxy.example/b"},
			{Tool: via.Tool, Action: ActionNetwork, URL: "https://other.example", ViaURL: via.ViaURL},
		} {
			if next != first {
				require.Equal(t, OutcomePolicyDeny, gate(t.Context(), svc, "child", "changed", next).Outcome)
			}
		}
	}
}

func TestViaPendingRequestRespectsNewServiceDenial(t *testing.T) {
	t.Parallel()
	svc := NewPermissionService(t.TempDir(), ModeManual, nil)
	svc.RegisterChild("child", "root")
	events := svc.Subscribe(t.Context())
	via := Access{Tool: "WebFetch", Action: ActionNetwork, URL: "https://docs.example", ViaURL: "https://proxy.example/ds"}
	paired := gateAsync(t.Context(), svc, "child", "via", via)
	pending := (<-events).Payload
	direct := gateAsync(t.Context(), svc, "root", "direct", Access{Tool: "Fetch", Action: ActionNetwork, URL: via.ViaURL})
	require.True(t, svc.DenyPersistent((<-events).Payload))
	require.Equal(t, OutcomeUserDeny, direct().Outcome)
	require.False(t, svc.Grant(pending))
	require.Equal(t, OutcomeUserDeny, paired().Outcome)
}

func TestViaRespectsSessionDenials(t *testing.T) {
	t.Parallel()
	via := Access{Tool: "WebFetch", Action: ActionNetwork, URL: "https://docs.example/a", ViaURL: "https://proxy.example/ds"}
	for _, denied := range []Access{
		via,
		{Tool: "Fetch", Action: ActionNetwork, URL: via.URL},
		{Tool: "Fetch", Action: ActionNetwork, URL: "https://PROXY.example./"},
		{Tool: "Fetch", Action: ActionNetwork, URL: "https://Docs.example./"},
	} {
		svc := NewPermissionService(t.TempDir(), ModeManual, nil)
		svc.RegisterChild("child", "root")
		events := svc.Subscribe(t.Context())
		wait := gateAsync(t.Context(), svc, "root", "denied", denied)
		require.True(t, svc.DenyPersistent((<-events).Payload))
		require.Equal(t, OutcomeUserDeny, wait().Outcome)
		svc.SetSessionUnattended("root", true)
		require.Equal(t, OutcomeUserDeny, gate(t.Context(), svc, "child", "via", via).Outcome)
	}
}
