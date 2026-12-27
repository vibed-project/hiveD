package policy

import (
	"strings"
	"testing"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
)

func TestValidEgressHost(t *testing.T) {
	for _, tc := range []struct {
		host string
		ok   bool
	}{
		{"api.example.com", true},
		{"localhost", true},
		{"*.example.com", true},
		{"*.api.example.com", true},
		{"", false},
		{"*.com", false},
		{"*", false},
		{"api.example.com:443", false},
		{"API.example.com", false},
		{"https://api.example.com", false},
		{"a.*.example.com", false},
		{"-bad.example.com", false},
		{"10.0.0.1", true},
		{strings.Repeat("a", 64) + ".com", false},
	} {
		if err := ValidEgressHost(tc.host); (err == nil) != tc.ok {
			t.Errorf("ValidEgressHost(%q) = %v, want ok %v", tc.host, err, tc.ok)
		}
	}
}

func TestCovers(t *testing.T) {
	for _, tc := range []struct {
		p, r string
		want bool
	}{
		{"api.example.com", "api.example.com", true},
		{"api.example.com", "other.example.com", false},
		{"*.example.com", "api.example.com", true},
		{"*.example.com", "a.b.example.com", true},
		{"*.example.com", "*.api.example.com", true},
		{"*.example.com", "*.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "badexample.com", false},
		{"*.api.example.com", "*.example.com", false},
		{"api.example.com", "*.example.com", false},
	} {
		if got := covers(tc.p, tc.r); got != tc.want {
			t.Errorf("covers(%q, %q) = %v, want %v", tc.p, tc.r, got, tc.want)
		}
	}
}

func TestCheckEgress(t *testing.T) {
	egress := func(allow, deny []string) *v1alpha1.PolicySpec {
		return &v1alpha1.PolicySpec{Egress: &v1alpha1.EgressRules{Allow: allow, Deny: deny}}
	}
	tools := &v1alpha1.PolicySpec{Tools: &v1alpha1.ToolRules{Deny: []*v1alpha1.ToolMatcher{{Tool: "shell"}}}}
	for _, tc := range []struct {
		name   string
		eff    *v1alpha1.EffectivePolicy
		host   string
		policy string // the refusing Policy; "-" means allowed
		reason string
	}{
		{"no Policy", effective(), "api.example.com", "", "no Policy allows"},
		{"a Policy without egress rules", effective(applied("t", tools)), "api.example.com", "", "no Policy allows"},
		{"exact allow", effective(applied("e", egress([]string{"api.example.com"}, nil))), "api.example.com", "-", ""},
		{"wildcard allow", effective(applied("e", egress([]string{"*.example.com"}, nil))), "api.example.com", "-", ""},
		{"wildcard request under a wildcard", effective(applied("e", egress([]string{"*.example.com"}, nil))), "*.cdn.example.com", "-", ""},
		{"not in the allow list", effective(applied("e", egress([]string{"api.example.com"}, nil))), "evil.com", "e", "does not allow"},
		{"an exact allow does not cover a wildcard", effective(applied("e", egress([]string{"api.example.com"}, nil))), "*.example.com", "e", "does not allow"},
		{"deny wins", effective(applied("e", egress([]string{"*.example.com"}, []string{"api.example.com"}))), "api.example.com", "e", "denies"},
		{"a deny inside a wildcard refuses the wildcard",
			effective(applied("e", egress([]string{"*.example.com"}, []string{"admin.example.com"}))), "*.example.com", "e", "denies"},
		{"a deny elsewhere does not matter",
			effective(applied("e", egress([]string{"*.example.com"}, []string{"admin.example.com"}))), "api.example.com", "-", ""},
		{"a deny-only Policy allows nothing", effective(applied("d", egress(nil, []string{"evil.com"}))), "api.example.com", "", "no Policy allows"},
		{"every allow list must cover it", effective(
			applied("a", egress([]string{"*.example.com"}, nil)),
			applied("b", egress([]string{"cdn.example.com"}, nil))), "api.example.com", "b", "does not allow"},
		{"two allow lists that both cover it", effective(
			applied("a", egress([]string{"*.example.com"}, nil)),
			applied("b", egress([]string{"api.example.com"}, nil))), "api.example.com", "-", ""},
		{"an allow plus a Policy without egress rules", effective(
			applied("a", egress([]string{"api.example.com"}, nil)), applied("t", tools)), "api.example.com", "-", ""},
		{"a deny in another Policy", effective(
			applied("a", egress([]string{"*.example.com"}, nil)),
			applied("d", egress(nil, []string{"*.example.com"}))), "api.example.com", "d", "denies"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := CheckEgress(tc.eff, tc.host)
			if tc.policy == "-" {
				if d != nil {
					t.Fatalf("refused: %v", d)
				}
				return
			}
			if d == nil || d.Policy != tc.policy || !strings.Contains(d.Reason, tc.reason) {
				t.Fatalf("denial = %+v, want Policy %q and a reason with %q", d, tc.policy, tc.reason)
			}
		})
	}
}

func TestCheckEgressAll(t *testing.T) {
	eff := effective(applied("e", &v1alpha1.PolicySpec{Egress: &v1alpha1.EgressRules{Allow: []string{"api.example.com"}}}))
	if h, d := CheckEgressAll(eff, []string{"api.example.com"}); d != nil {
		t.Fatalf("refused %s: %v", h, d)
	}
	if h, d := CheckEgressAll(eff, []string{"api.example.com", "evil.com"}); d == nil || h != "evil.com" {
		t.Fatalf("CheckEgressAll = %q, %v", h, d)
	}
	if h, d := CheckEgressAll(eff, nil); d != nil {
		t.Fatalf("no hosts refused %s: %v", h, d)
	}
	if got := (&Denial{Reason: "no Policy allows egress to x"}).Error(); got != "no Policy allows egress to x" {
		t.Fatalf("Error() = %q", got)
	}
}
