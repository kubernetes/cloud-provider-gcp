/*
Copyright 2020 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/spf13/cobra"

	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/cloud-provider-gcp/cmd/auth-provider-gcp/provider"
	"k8s.io/cloud-provider-gcp/pkg/credentialconfig"
	"k8s.io/cloud-provider-gcp/pkg/gcpcredential"
	klog "k8s.io/klog/v2"
	credentialproviderapi "k8s.io/kubelet/pkg/apis/credentialprovider/v1"
)

const (
	gcrAuthFlow             = "gcr"
	adcAuthFlow             = "adc"
	dockerConfigAuthFlow    = "dockercfg"
	dockerConfigURLAuthFlow = "dockercfg-url"
)

// CredentialOptions contains a representation of the options passed to the credential provider.
type CredentialOptions struct {
	AuthFlow         string
	IdentityProvider string
	ProjectID        string
	WorkloadPool     string
	STSEndpoint      string
}

// ErrWorkloadPoolOrProjectIDRequired is returned when --identity-provider is set but neither --workload-pool nor --project-id is set.
var ErrWorkloadPoolOrProjectIDRequired = errors.New("either --workload-pool or --project-id is required when --identity-provider is set")

// ErrInvalidSTSEndpoint is returned when --sts-endpoint is not a valid https URL.
var ErrInvalidSTSEndpoint = errors.New("invalid --sts-endpoint")

// AuthFlowFlagError represents an error that occurred during flag validation.
type AuthFlowFlagError struct {
	flagValue string
}

// Error implements error.Error.
func (a *AuthFlowFlagError) Error() string {
	return fmt.Sprintf("invalid value %q for authFlow (must be one of %q, %q, %q, or %q)", a.flagValue, gcrAuthFlow, adcAuthFlow, dockerConfigAuthFlow, dockerConfigURLAuthFlow)
}

// Is implements the Is function that errors.Is checks for.
func (a *AuthFlowFlagError) Is(err error) bool {
	_, ok := err.(*AuthFlowFlagError)
	return ok
}

// AuthFlowTypeError represents an indication that an unrecognized auth flow was passed.
type AuthFlowTypeError struct {
	requestedFlow string
}

// Error implements error.Error.
func (p *AuthFlowTypeError) Error() string {
	return fmt.Sprintf("unrecognized auth flow %q", p.requestedFlow)
}

// Is implements the Is function that errors.Is checks for.
func (p *AuthFlowTypeError) Is(err error) bool {
	_, ok := err.(*AuthFlowTypeError)
	return ok
}

// NewGetCredentialsCommand returns a cobra command that retrieves auth credentials after validating flags.
func NewGetCredentialsCommand() (*cobra.Command, error) {
	var options CredentialOptions
	cmd := &cobra.Command{
		Use:   "get-credentials",
		Short: "Get authentication credentials",
		PreRunE: func(cmd *cobra.Command, args []string) error {
			return validateFlags(&options)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return getCredentials(options)
		},
	}
	defineFlags(cmd, &options)
	return cmd, nil
}

func providerFromFlow(flow string, req credentialproviderapi.CredentialProviderRequest, options CredentialOptions) (credentialconfig.DockerConfigProvider, error) {
	transport := utilnet.SetTransportDefaults(&http.Transport{})
	switch flow {
	case gcrAuthFlow:
		return provider.MakeRegistryProvider(transport, req.ServiceAccountToken, req.ServiceAccountAnnotations, options.IdentityProvider, options.ProjectID, options.WorkloadPool, options.STSEndpoint), nil
	case adcAuthFlow:
		return provider.MakeApplicationDefaultCredentialsProvider(transport), nil
	case dockerConfigAuthFlow:
		return provider.MakeDockerConfigProvider(transport), nil
	case dockerConfigURLAuthFlow:
		return provider.MakeDockerConfigURLProvider(transport), nil
	default:
		return nil, &AuthFlowTypeError{requestedFlow: flow}
	}
}

func getCredentials(options CredentialOptions) error {
	klog.V(2).Infof("get-credentials (authFlow %s)", options.AuthFlow)
	if options.IdentityProvider != "" {
		klog.V(2).Infof("auth-provider-gcp: Workload Identity flow is enabled (identity-provider: %q)", options.IdentityProvider)
	}
	unparsedRequest, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	var authRequest credentialproviderapi.CredentialProviderRequest
	err = json.Unmarshal(unparsedRequest, &authRequest)
	if err != nil {
		return fmt.Errorf("error unmarshaling auth credential request: %w", err)
	}
	authProvider, err := providerFromFlow(options.AuthFlow, authRequest, options)
	if err != nil {
		return err
	}
	authCredentials, err := provider.GetResponse(authRequest, authProvider)
	if err != nil {
		return fmt.Errorf("error getting authentication response from provider: %w", err)
	}
	jsonResponse, err := json.Marshal(authCredentials)
	if err != nil {
		// The error from json.Marshal is intentionally not included so as to not leak credentials into the logs
		return fmt.Errorf("error marshaling credentials")
	}
	// Emit authentication response for kubelet to consume
	fmt.Println(string(jsonResponse))
	return nil
}

func defineFlags(credCmd *cobra.Command, options *CredentialOptions) {
	credCmd.Flags().StringVarP(&options.AuthFlow, "authFlow", "a", gcrAuthFlow, fmt.Sprintf("authentication flow (valid values are %q, %q, %q, and %q). %q uses Google Application Default Credentials, e.g. the credentials file named by GOOGLE_APPLICATION_CREDENTIALS.", gcrAuthFlow, adcAuthFlow, dockerConfigAuthFlow, dockerConfigURLAuthFlow, adcAuthFlow))
	credCmd.Flags().StringVar(&options.IdentityProvider, "identity-provider", "", "Target Identity Provider URL to request federated tokens from. Only takes effect when --authFlow=gcr. If configured, it enables Workload Identity flow.")
	credCmd.Flags().StringVar(&options.ProjectID, "project-id", "", "The GCP Project ID. Only used when --workload-pool is not set, to construct the default <project-id>.svc.id.goog workload pool; ignored if --workload-pool is set. Either --workload-pool or --project-id is required when --identity-provider is set.")
	credCmd.Flags().StringVar(&options.WorkloadPool, "workload-pool", "", "The Workload Identity pool used in the STS audience (e.g. <project-id>.svc.id.goog, or <project-id>.<universe>.svc.id.goog in non-default universes). Takes precedence over --project-id when both are set. Either --workload-pool or --project-id is required when --identity-provider is set.")
	credCmd.Flags().StringVar(&options.STSEndpoint, "sts-endpoint", "", "Optional override for the Security Token Service (STS) endpoint URL (accepts https://<host> or https://<host>/v1/token). If unset, it is derived from GCE metadata universe/universe-domain as https://sts.<universe-domain>/v1/token, falling back to https://sts.googleapis.com/v1/token when universe-domain is not defined (404).")
}

func validateFlags(options *CredentialOptions) error {
	if options.AuthFlow != gcrAuthFlow && options.AuthFlow != adcAuthFlow && options.AuthFlow != dockerConfigAuthFlow && options.AuthFlow != dockerConfigURLAuthFlow {
		return &AuthFlowFlagError{flagValue: options.AuthFlow}
	}
	if options.IdentityProvider != "" && options.AuthFlow != gcrAuthFlow {
		klog.Warningf("auth-provider-gcp: --identity-provider was set but --authFlow is %q. This flag only has effect when --authFlow=gcr.", options.AuthFlow)
	}
	if options.IdentityProvider != "" && options.WorkloadPool == "" && options.ProjectID == "" {
		return ErrWorkloadPoolOrProjectIDRequired
	}
	if options.STSEndpoint != "" {
		normalized, err := gcpcredential.NormalizeSTSEndpoint(options.STSEndpoint)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidSTSEndpoint, err)
		}
		options.STSEndpoint = normalized
	}
	return nil
}
