// Package awsconfig loads the AWS configuration for every AWS client lux
// has, and keeps credentials out of the errors of retrieving them. The
// errors of the calls the clients then make are not touched: a caller whose
// answers carry credentials withholds those itself.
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

// Load is config.LoadDefaultConfig, except that the errors of the returned
// config's credentials go through withoutOutput.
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

// withoutOutput replaces, not wraps, the SDK's errors that can quote
// credentials from the answer they came from. Every other error stays in full.
func withoutOutput(err error) error {
	if pe := (*processcreds.ProviderError)(nil); errors.As(err, &pe) {
		return errors.New("credential_process failed (its output is not shown)")
	}
	// endpointcreds' EndpointError, whose package is internal to the SDK: no
	// other error of its has both a status and a code.
	var ee interface {
		smithy.APIError
		HTTPStatusCode() int
	}
	if errors.As(err, &ee) {
		return endpointStatus(ee.HTTPStatusCode())
	}
	if de := (*smithy.DeserializationError)(nil); errors.As(err, &de) {
		return errors.New("the answer to a request for credentials could not be read (it is not shown)")
	}
	return err
}

// endpointStatus keeps the status as a method too: the SDK retries by it.
type endpointStatus int

func (s endpointStatus) Error() string {
	return fmt.Sprintf("the container credentials endpoint answered status %d (its answer is not shown)", int(s))
}

func (s endpointStatus) HTTPStatusCode() int { return int(s) }
