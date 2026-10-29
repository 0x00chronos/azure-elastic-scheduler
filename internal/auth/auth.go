// Package auth constructs exactly the credential selected in YAML, without fallback.
package auth

import (
	"errors"
	"fmt"
	"os"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

func Cloud(name string) cloud.Configuration {
	if name == "china" {
		return cloud.AzureChina
	}
	return cloud.AzurePublic
}

func New(a config.Auth, azure config.Azure) (azcore.TokenCredential, error) {
	if err := a.Validate(); err != nil {
		return nil, err
	}
	opts := azcore.ClientOptions{Cloud: Cloud(azure.Cloud)}
	switch a.Type {
	case "service_principal":
		secret, ok := os.LookupEnv(a.ClientSecretEnv)
		if !ok || secret == "" {
			return nil, fmt.Errorf("environment variable %s is missing or empty", a.ClientSecretEnv)
		}
		credential, err := azidentity.NewClientSecretCredential(a.TenantID, a.ClientID, secret, &azidentity.ClientSecretCredentialOptions{ClientOptions: opts})
		if err != nil {
			return nil, errors.New("cannot construct service principal credential; check authentication configuration")
		}
		return credential, nil
	case "azure_cli":
		credential, err := azidentity.NewAzureCLICredential(&azidentity.AzureCLICredentialOptions{TenantID: a.TenantID, Subscription: azure.SubscriptionID})
		if err != nil {
			return nil, errors.New("cannot construct Azure CLI credential; install Azure CLI and run az login")
		}
		return credential, nil
	case "managed_identity":
		mi := &azidentity.ManagedIdentityCredentialOptions{ClientOptions: opts}
		if a.ClientID != "" {
			mi.ID = azidentity.ClientID(a.ClientID)
		}
		credential, err := azidentity.NewManagedIdentityCredential(mi)
		if err != nil {
			return nil, errors.New("cannot construct managed identity credential for this host")
		}
		return credential, nil
	}
	return nil, errors.New("unsupported authentication type")
}
