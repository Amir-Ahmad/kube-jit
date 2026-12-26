package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/approval"
	"github.com/Amir-Ahmad/kube-jit/internal/controller"
	"github.com/Amir-Ahmad/kube-jit/internal/telegram"
)

type config struct {
	Namespace string        `env:"PROXY_NAMESPACE,notEmpty"`
	Retention time.Duration `env:"REQUEST_RETENTION"`
}

func loadConfig() (config, error) {
	c, err := env.ParseAs[config]()
	if err != nil {
		return config{}, err
	}
	if c.Retention < 0 {
		return config{}, errors.New("REQUEST_RETENTION must be non-negative")
	}
	return c, nil
}

func main() {
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if err := run(ctrl.SetupSignalHandler()); err != nil {
		slog.Error("kube-jit stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	c, err := loadConfig()
	if err != nil {
		return err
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
		Scheme:                        scheme,
		Cache:                         cache.Options{DefaultNamespaces: map[string]cache.Config{c.Namespace: {}}},
		Metrics:                       metrics.Options{BindAddress: "0"},
		HealthProbeBindAddress:        ":8081",
		LeaderElection:                true,
		LeaderElectionReleaseOnCancel: true,
		LeaderElectionNamespace:       c.Namespace,
		LeaderElectionID:              "kube-jit",
	})
	if err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	// Standbys must be ready before a rolling update can retire the leader.
	if err := mgr.AddReadyzCheck("cache", func(r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if !mgr.GetCache().WaitForCacheSync(ctx) {
			return errors.New("cache not synced")
		}
		return nil
	}); err != nil {
		return err
	}
	reconciler := &controller.JITAccessRequestReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Retention: c.Retention,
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
