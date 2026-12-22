// Package awsconfig loads the AWS configuration for every AWS client lux
// has, so that no error of theirs carries credentials.
package awsconfig

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
	"github.com/aws/smithy-go"
)

// Load is config.LoadDefaultConfig, except for the errors of the returned
// config's credentials: those that quote what a credential_process or the
// container credentials endpoint answered are replaced, not wrapped.
func Load(ctx context.Context, optFns ...func(*config.LoadOptions) error) (aws.Config, error) {
	cfg, err := config.LoadDefaultConfig(ctx, optFns...)
	if err != nil {
		return cfg, err
	}
	// The SDK returns a cache already; another one around it would hide it.
	cache, ok := cfg.Credentials.(*aws.CredentialsCache)
	if !ok {
		cache = aws.NewCredentialsCache(cfg.Credentials)
	}
	cfg.Credentials = provider{cache}
	return cfg, nil
}

// provider embeds the cache for the methods the SDK looks for on a
// provider: IsCredentialsProvider (anonymous credentials) and ProviderSources.
type provider struct{ *aws.CredentialsCache }

func (p provider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	creds, err := p.CredentialsCache.Retrieve(ctx)
	return creds, withoutOutput(err)
}

var errProcess = errors.New("credential_process failed (its output is not shown)")

func withoutOutput(err error) error {
	if pe := (*processcreds.ProviderError)(nil); errors.As(err, &pe) {
		return errProcess
	}
	if ee := endpointError(nil); errors.As(err, &ee) {
		return endpointStatus(ee.HTTPStatusCode())
	}
	return err
}

// endpointError matches endpointcreds' EndpointError, whose package is
// internal to the SDK: no other error of its has both a status and a code.
type endpointError interface {
	smithy.APIError
	HTTPStatusCode() int
}

// endpointStatus keeps the status as a method too: the SDK retries by it.
type endpointStatus int

func (s endpointStatus) Error() string {
	return fmt.Sprintf("the container credentials endpoint answered status %d (its answer is not shown)", int(s))
}

func (s endpointStatus) HTTPStatusCode() int { return int(s) }
