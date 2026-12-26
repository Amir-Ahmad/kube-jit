package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/approval"
	"github.com/Amir-Ahmad/kube-jit/internal/controller"
	"github.com/Amir-Ahmad/kube-jit/internal/telegram"
)

func main() {
	ns := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "trusted proxy namespace (defaults to POD_NAMESPACE)")
	retention := flag.Duration("request-retention", 0, "time to keep completed requests after the decision or grant ends (0 disables cleanup)")
	flag.Parse()
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if err := run(ctrl.SetupSignalHandler(), *ns, *retention); err != nil {
		slog.Error("kube-jit stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, namespace string, retention time.Duration) error {
	if retention < 0 {
		return errors.New("--request-retention must be non-negative")
	}
	if namespace == "" {
		return errors.New("set --namespace or POD_NAMESPACE")
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return err
	}
	if err := jit.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		Cache:                   cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
		Metrics:                 metrics.Options{BindAddress: "0"},
		LeaderElection:          true,
		LeaderElectionNamespace: namespace,
		LeaderElectionID:        "kube-jit",
	})
	if err != nil {
		return err
	}
	reconciler := &controller.JITAccessRequestReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Retention: retention,
		Resolve:   resolveProvider,
	}
	rotated := make(chan event.GenericEvent, 64)
	if err := telegram.SetupWithManager(mgr, reconciler.Decide, rotated); err != nil {
		return err
	}
	if err := reconciler.SetupWithManager(mgr, rotated); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

func resolveProvider(ctx context.Context, reader client.Reader, gateway *jit.JITApprovalGateway) (approval.Provider, error) {
	switch {
	case gateway.Spec.Telegram != nil:
		return telegram.NewBot(ctx, reader, gateway)
	default:
		return nil, errors.New("unsupported approval gateway provider")
	}
}
