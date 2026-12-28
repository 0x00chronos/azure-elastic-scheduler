package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/0x00chronos/azure-elastic-scheduler/internal/auth"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azlog "github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

func main() {
	// Explicitly suppress SDK HTTP body logging before creating any Azure client.
	azlog.SetListener(nil)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := runCluster(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
}
func defaultClusterService(c config.Config, logger *slog.Logger, readOnly bool) (clusterProvider, error) {
	credential, err := auth.New(c.Auth, c.Azure)
	if err != nil {
		return nil, err
	}
	opts := &arm.ClientOptions{ClientOptions: azcore.ClientOptions{Cloud: auth.Cloud(c.Azure.Cloud)}}
	if readOnly {
		opts.PerCallPolicies = append(opts.PerCallPolicies, readOnlyARMPolicy{})
	}
	service, err := azurevm.New(c.Azure.SubscriptionID, credential, opts, azurevm.WithLogger(logger))
	if err != nil {
		return nil, errors.New("construct Azure clients failed")
	}
	return service, nil
}

type readOnlyARMPolicy struct{}

func (readOnlyARMPolicy) Do(req *policy.Request) (*http.Response, error) {
	if req.Raw().Method != http.MethodGet && req.Raw().Method != http.MethodHead {
		return nil, errors.New("dry-run blocked a non-read-only ARM request")
	}
	return req.Next()
}
func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		return errors.New("write command JSON result failed")
	}
	return nil
}
