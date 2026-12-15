package court

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/maximhq/bifrost/core/schemas"
)

// awsProbeTimeout bounds the default credential chain probe so startup never
// hangs on machines without AWS setup.
const awsProbeTimeout = 3 * time.Second

// awsChainProbe reports whether the AWS default credential chain resolves.
// It is a variable so tests can replace it and stay hermetic.
var awsChainProbe = probeAWSChain

var (
	awsChainOnce   sync.Once
	awsChainResult bool
)

func probeAWSChain() bool {
	ctx, cancel := context.WithTimeout(context.Background(), awsProbeTimeout)
	defer cancel()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		slog.Debug("bedrock: AWS config load failed", "error", err)
		return false
	}
	if _, err := cfg.Credentials.Retrieve(ctx); err != nil {
		// In containers on EC2, IMDSv2 needs --http-put-response-hop-limit 2.
		slog.Debug("bedrock: AWS default credential chain unavailable", "error", err)
		return false
	}
	return true
}

// HasAWSChainCredentials reports whether the AWS default credential chain
// (env, profile, SSO, EC2 IMDS, ...) yields credentials. The result is cached
// for the life of the process. Resolved credentials are discarded.
func HasAWSChainCredentials() bool {
	awsChainOnce.Do(func() { awsChainResult = awsChainProbe() })
	return awsChainResult
}

// awsRegion returns AWS_REGION, then AWS_DEFAULT_REGION, or "".
func awsRegion(lookup func(string) string) string {
	if r := lookup("AWS_REGION"); r != "" {
		return r
	}
	return lookup("AWS_DEFAULT_REGION")
}

// bedrockKey builds the Bedrock key. Empty access and secret keys make Bifrost
// resolve and refresh credentials through the AWS default chain.
func bedrockKey(accessKey, secretKey, sessionToken, region string) schemas.Key {
	enabled := true
	cfg := &schemas.BedrockKeyConfig{
		AccessKey: schemas.SecretVar{Val: accessKey},
		SecretKey: schemas.SecretVar{Val: secretKey},
	}
	if sessionToken != "" {
		cfg.SessionToken = &schemas.SecretVar{Val: sessionToken}
	}
	if region != "" {
		cfg.Region = &schemas.SecretVar{Val: region}
	}
	return schemas.Key{
		ID:               "bedrock_aws",
		Name:             "Bedrock AWS Credentials",
		Models:           []string{"*"},
		Weight:           1.0,
		Enabled:          &enabled,
		BedrockKeyConfig: cfg,
	}
}

// AWSKeysFromEnv snapshots the AWS settings Bedrock needs into a key map.
// Static keys win; otherwise a successful chain probe sets AWS_USE_DEFAULT_CHAIN
// so the daemon uses a keyless key. Region is passed along when set.
func AWSKeysFromEnv(keys map[string]string) {
	if k := os.Getenv("AWS_ACCESS_KEY_ID"); k != "" {
		keys["AWS_ACCESS_KEY_ID"] = k
	}
	if k := os.Getenv("AWS_SECRET_ACCESS_KEY"); k != "" {
		keys["AWS_SECRET_ACCESS_KEY"] = k
	}
	if k := os.Getenv("AWS_SESSION_TOKEN"); k != "" {
		keys["AWS_SESSION_TOKEN"] = k
	}
	if r := awsRegion(os.Getenv); r != "" {
		keys["AWS_REGION"] = r
	}
	if hasAWSEnvCredentials() {
		return
	}
	if HasAWSChainCredentials() {
		keys["AWS_USE_DEFAULT_CHAIN"] = "true"
	}
}
