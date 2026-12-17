package server

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/marcioapm/lux/internal/spec"
)

// IntegrationProblems is what makes integration in unusable with the
// registry host, each naming key (registry.integrations.<name>). Its
// lists are checked raw, as a RunSpec's are, and must be canonical-able.
func (in RegistryIntegration) Problems(key, host string) []string {
	var problems []string
	if in.ServiceAccountID == "" || strings.TrimSpace(in.ServiceAccountID) != in.ServiceAccountID || !strings.HasPrefix(in.ServiceAccountID, "sa_") {
		problems = append(problems, fmt.Sprintf("%s.service_account_id %q: want a service account id (sa_...)", key, in.ServiceAccountID))
	}
	if p := spec.RegistryRepoPrefixProblem(in.RepoPrefix); p != "" {
		problems = append(problems, fmt.Sprintf("%s.repo_prefix %q: %s", key, in.RepoPrefix, p))
	}
	ceiling := spec.RegistryAccess{Read: in.Ceiling.Read, Push: in.Ceiling.Push}
	canon, lp := ceiling.Canonical(key)
	problems = append(problems, lp...)
	if len(lp) == 0 {
		// A push entry outside read could never be granted: a request's
		// push must be within its own read, and that within this read.
		problems = append(problems, canon.PushOutsideRead(key)...)
		if in.RepoPrefix != "" {
			problems = append(problems, canon.RegistryNameProblems(key, in.RepoPrefix)...)
		}
	}
	m := containerRoleRe.FindStringSubmatch(in.ContainerRoleARN)
	switch {
	case strings.HasSuffix(host, ".amazonaws.com.cn"):
		// Compiled ARNs are arn:aws:...; a China host would get them wrong.
		problems = append(problems, fmt.Sprintf("%s: registry.host %q: integrations support the aws partition only", key, host))
	case m == nil:
		problems = append(problems, fmt.Sprintf("%s.container_role_arn %q: want arn:aws:iam::<account>:role/<name>", key, in.ContainerRoleARN))
	case !strings.HasPrefix(host, m[1]+"."):
		problems = append(problems, fmt.Sprintf("%s.container_role_arn %q: its account is not registry.host's (%s)", key, in.ContainerRoleARN, host))
	}
	return problems
}

// registryIntegration is the ceiling configured for the principal: by its
// authenticated tenant and service account, never by anything the request
// names. ok false: none (a person, an operator, another account).
func (c RegistryConfig) registryIntegration(p Principal) (RegistryIntegration, bool) {
	if p.ServiceAccountID == "" || p.TenantID == "" || p.Operator {
		return RegistryIntegration{}, false
	}
	for _, in := range c.Integrations {
		if in.ServiceAccountID == p.ServiceAccountID {
			return in, true
		}
	}
	return RegistryIntegration{}, false
}

func errRegistryAccessDenied(f string, a ...any) *HTTPError {
	return errf(http.StatusForbidden, "registry_access_denied", f, a...)
}

// checkRegistryAccess admits a normalized spec's registry.access for p:
// only a service account with a configured ceiling, and only wholly
// within it. Returns the canonical access (nil without one) and the
// integration it is under. Nothing is narrowed: any entry outside fails
// the whole request.
func (s *Server) checkRegistryAccess(p Principal, sp spec.RunSpec) (*spec.RegistryAccess, RegistryIntegration, error) {
	if sp.Registry == nil || sp.Registry.Access == nil {
		return nil, RegistryIntegration{}, nil
	}
	cfg := s.cfg.Registry
	if len(cfg.Integrations) == 0 {
		return nil, RegistryIntegration{}, errRegistryAccessDenied("registry.access: this luxd has no registry integrations configured")
	}
	in, ok := cfg.registryIntegration(p)
	if !ok {
		return nil, RegistryIntegration{}, errRegistryAccessDenied("registry.access: only a service account with a registry integration may set it, and this caller has none")
	}
	a := *sp.Registry.Access
	if problems := a.OutsideCeiling("registry.access", in.Ceiling); len(problems) > 0 {
		he := errRegistryAccessDenied("registry.access: outside integration %s's ceiling: %s", in.Name, strings.Join(problems, "; "))
		he.Details = problems
		return nil, in, he
	}
	if problems := a.RegistryNameProblems("registry.access", in.RepoPrefix); len(problems) > 0 {
		return nil, in, invalidSpec(&spec.ValidationError{Problems: problems})
	}
	if _, err := CompileRegistryPolicy(RegistryPolicyTarget{Region: cfg.Region, RepoPrefix: in.RepoPrefix, ContainerRoleARN: in.ContainerRoleARN}, a); err != nil {
		var tooLarge *RegistryPolicyTooLargeError
		if errors.As(err, &tooLarge) {
			return nil, in, errRegistryPolicyTooLarge(tooLarge)
		}
		return nil, in, err
	}
	return &a, in, nil
}

// checkRegistryReplay: an Idempotency-Key replay must ask for the grant
// the first submit recorded, or none if it recorded none.
func checkRegistryReplay(existing *Run, access *spec.RegistryAccess) error {
	var had *spec.RegistryAccess
	if existing.Registry != nil {
		had = &spec.RegistryAccess{Read: existing.Registry.Read, Push: existing.Registry.Push}
	}
	same := (had == nil) == (access == nil)
	if same && had != nil {
		same = slices.Equal(had.Read, access.Read) && slices.Equal(had.Push, access.Push)
	}
	if !same {
		return errf(http.StatusConflict, "idempotency_conflict", "Idempotency-Key was used for Run %s, submitted with other registry.access", existing.ID)
	}
	return nil
}
