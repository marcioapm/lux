package shim

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/marcioapm/lux/internal/spec"
)

// registryExpiryMargin: a token this close to its expiry is not used.
const registryExpiryMargin = 5 * time.Minute

// registryScope is what the workload may do at the registry, and the token
// it is done with. Immutable once given to setScope.
type registryScope struct {
	revision   int
	host       string // the registry's, no scheme
	repoPrefix string // goes before every repository name
	region     string
	read, push []string // canonical entries, relative to repoPrefix
	token      string
	expiresAt  time.Time

	// red knows only the token. The shim's own Redactor is replaced as a
	// whole by Set, and a workload secret found by chance in a digest or an
	// upload's state must not break a header.
	red *Redactor
}

var (
	registryHostRe   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?(?::[0-9]{1,5})?$`)
	registryRegionRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

// prepare checks s and returns the copy the proxy keeps. Errors never
// contain the token.
func (s registryScope) prepare() (*registryScope, error) {
	if !registryHostRe.MatchString(s.host) {
		return nil, fmt.Errorf("registry host %q", s.host)
	}
	if !registryRegionRe.MatchString(s.region) {
		return nil, fmt.Errorf("registry region %q", s.region)
	}
	if p := spec.RegistryRepoPrefixProblem(s.repoPrefix); p != "" {
		return nil, fmt.Errorf("registry prefix %q: %s", s.repoPrefix, p)
	}
	if s.token == "" {
		return nil, errors.New("registry token is empty")
	}
	for _, e := range slices.Concat(s.read, s.push) {
		if p := spec.RegistryPathProblem(e); p != "" {
			return nil, fmt.Errorf("registry path %q: %s", e, p)
		}
	}
	s.read = append([]string{}, s.read...)
	s.push = append([]string{}, s.push...)
	user := "AWS:" + s.token
	s.red = NewRedactor(map[string]string{
		"registry-token":     s.token,
		"registry-auth":      user,
		"registry-token-url": base64.RawURLEncoding.EncodeToString([]byte(s.token)),
		"registry-auth-url":  base64.RawURLEncoding.EncodeToString([]byte(user)),
	})
	return &s, nil
}

func (s *registryScope) ready() bool {
	return s != nil && time.Until(s.expiresAt) > registryExpiryMargin
}

func (s *registryScope) authorization() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("AWS:"+s.token))
}

func (s *registryScope) allows(name string, action registryAction) bool {
	switch action {
	case registryRead:
		return registryWithin(name, s.read)
	case registryPush:
		return registryWithin(name, s.push)
	}
	return false
}

// sameTarget: a name means the same repository in both scopes.
func (s *registryScope) sameTarget(o *registryScope) bool {
	return strings.EqualFold(s.host, o.host) && s.repoPrefix == o.repoPrefix
}
