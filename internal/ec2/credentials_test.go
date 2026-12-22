package ec2

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/marcioapm/lux/internal/awsconfig/awsconfigtest"
)

// No error of the provider's or the prices' quotes what a
// credential_process printed.
func TestCredentialProcessOutputStaysOutOfErrors(t *testing.T) {
	awsconfigtest.CredentialProcess(t)
	_, err := New("", slog.New(slog.DiscardHandler)).Launch(t.Context(), json.RawMessage(`{"region": "eu-west-1", "launchTemplate": "lt-1"}`), nil, map[string]string{})
	awsconfigtest.RequireHidden(t, err)
	p := NewPrices("us-east-1", "", "")
	_, err = p.OnDemand(t.Context(), "eu-west-1", "m7i.large")
	awsconfigtest.RequireHidden(t, err)
	_, err = p.SpotHistory(t.Context(), "eu-west-1a", "m7i.large", time.Now().Add(-time.Hour), time.Now())
	awsconfigtest.RequireHidden(t, err)
}
