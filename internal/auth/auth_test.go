package auth

import (
	"reflect"
	"strings"
	"testing"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

func TestExplicitCredentialTypes(t *testing.T) {
	azure := config.Azure{SubscriptionID: "11111111-1111-4111-8111-111111111111", Cloud: "public"}
	t.Setenv("TEST_AZURE_SP_SECRET", "unit-test-only-not-a-real-secret")
	cases := []struct {
		a    config.Auth
		want string
	}{
		{config.Auth{Type: "azure_cli"}, "*azidentity.AzureCLICredential"},
		{config.Auth{Type: "managed_identity"}, "*azidentity.ManagedIdentityCredential"},
		{config.Auth{Type: "managed_identity", ClientID: "22222222-2222-4222-8222-222222222222"}, "*azidentity.ManagedIdentityCredential"},
		{config.Auth{Type: "service_principal", TenantID: azure.SubscriptionID, ClientID: "22222222-2222-4222-8222-222222222222", ClientSecretEnv: "TEST_AZURE_SP_SECRET"}, "*azidentity.ClientSecretCredential"},
	}
	for _, tc := range cases {
		t.Run(tc.a.Type+tc.a.ClientID, func(t *testing.T) {
			cred, err := New(tc.a, azure)
			if err != nil {
				t.Fatal(err)
			}
			if got := reflect.TypeOf(cred).String(); got != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
}
func TestMissingSPSecretHasNoFallback(t *testing.T) {
	t.Setenv("TEST_AZURE_EMPTY_SECRET", "")
	a := config.Auth{Type: "service_principal", TenantID: "11111111-1111-4111-8111-111111111111", ClientID: "22222222-2222-4222-8222-222222222222", ClientSecretEnv: "TEST_AZURE_EMPTY_SECRET"}
	cred, err := New(a, config.Azure{Cloud: "public"})
	if err == nil || cred != nil {
		t.Fatal("missing secret did not fail")
	}
	if !strings.Contains(err.Error(), a.ClientSecretEnv) {
		t.Fatal("missing actionable env name")
	}
}
func TestInvalidAuthDoesNotFallback(t *testing.T) {
	if c, err := New(config.Auth{Type: "default"}, config.Azure{}); err == nil || c != nil {
		t.Fatal("invalid auth accepted")
	}
}
func TestClouds(t *testing.T) {
	if Cloud("china").ActiveDirectoryAuthorityHost == Cloud("public").ActiveDirectoryAuthorityHost {
		t.Fatal("cloud authority not selected")
	}
}
