package policy

import (
	"fmt"
	"regexp"
	"strings"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
)

// MaxEgressHosts is how many hosts an AgentVersion may ask for. vibeD takes
// at most 64 per job.
const MaxEgressHosts = 64

// hostName is a lower-case DNS name: labels of letters, digits and '-'.
var hostName = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidEgressHost reports whether h is an egress host: a lower-case host
// name without a port, such as "api.example.com", or a wildcard such as
// "*.example.com" whose base has at least two labels, so that no rule can
// cover a whole top-level domain.
func ValidEgressHost(h string) error {
	base, wild := strings.CutPrefix(h, "*.")
	switch {
	case len(h) > 253 || !hostName.MatchString(base):
		return fmt.Errorf("egress host %q: want a lower-case host name without a port, such as api.example.com, or *.example.com", h)
	case wild && !strings.Contains(base, "."):
		return fmt.Errorf("egress host %q: a wildcard needs a domain of at least two labels, such as *.example.com", h)
	}
	return nil
}

// covers reports whether the pattern p matches every host the pattern r
// matches: whether p allows everything r asks for. "*.example.com" covers
// "api.example.com" and "*.api.example.com", but not "example.com".
func covers(p, r string) bool {
	if p == r {
		return true
	}
	base, wild := strings.CutPrefix(p, "*.")
	if !wild {
		return false
	}
	return strings.HasSuffix(strings.TrimPrefix(r, "*."), "."+base)
}

// overlaps reports whether some host matches both patterns.
func overlaps(a, b string) bool { return covers(a, b) || covers(b, a) }

// CheckEgress decides whether a Run's Cells may reach host, which an
// AgentVersion asked for. Unlike tools and models, egress needs a Policy that
// allows it: a host is granted only when at least one Policy's allow list
// covers it, every Policy with an allow list covers it, and no deny overlaps
// it. A deny that overlaps a wildcard refuses the whole wildcard, because the
// Executor cannot grant a wildcard with a hole in it.
func CheckEgress(eff *v1alpha1.EffectivePolicy, host string) *Denial {
	allowed := false
	for _, p := range eff.GetPolicies() {
		rules := p.GetSpec().GetEgress()
		for _, d := range rules.GetDeny() {
			if overlaps(d, host) {
				return &Denial{Policy: p.GetName(), Reason: fmt.Sprintf("denies egress to %s (%s)", host, d)}
			}
		}
		if len(rules.GetAllow()) == 0 {
			continue
		}
		ok := false
		for _, a := range rules.GetAllow() {
			if covers(a, host) {
				ok = true
				break
			}
		}
		if !ok {
			return &Denial{Policy: p.GetName(), Reason: fmt.Sprintf("does not allow egress to %s", host)}
		}
		allowed = true
	}
	if !allowed {
		return &Denial{Reason: fmt.Sprintf("no Policy allows egress to %s", host)}
	}
	return nil
}

// CheckEgressAll checks every host an AgentVersion asks for, and returns the
// first refused host with its Denial.
func CheckEgressAll(eff *v1alpha1.EffectivePolicy, hosts []string) (string, *Denial) {
	for _, h := range hosts {
		if d := CheckEgress(eff, h); d != nil {
			return h, d
		}
	}
	return "", nil
}
