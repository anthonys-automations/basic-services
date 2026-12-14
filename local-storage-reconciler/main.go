// Command local-storage-reconciler runs one reconciliation pass over one
// StatefulSet and exits; see README.md for the contract and exit codes.
package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/anthonys-automations/basic-services/local-storage-reconciler/internal/config"
	"github.com/anthonys-automations/basic-services/local-storage-reconciler/internal/kube"
	"github.com/anthonys-automations/basic-services/local-storage-reconciler/internal/reconciler"
)

// passTimeout keeps a whole pass inside the CronJob's 300 s activeDeadlineSeconds.
const passTimeout = 240 * time.Second

const (
	exitFailed = 1
	exitConfig = 2
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	code := run(ctx, os.LookupEnv, os.Stdout, inCluster, time.Now)
	stop()
	os.Exit(code)
}

func inCluster() (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return kube.NewClient(cfg)
}

func run(ctx context.Context, lookup func(string) (string, bool), out io.Writer,
	newClient func() (kubernetes.Interface, error), now func() time.Time) int {
	log := slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{ReplaceAttr: utcTime}))
	commit, _ := lookup("GIT_COMMIT")

	cfg, err := config.Load(lookup)
	if err != nil {
		log.Error("configuration error", "event", "config_error", "error", err.Error(), "exit_code", exitConfig, "git_commit", commit)
		return exitConfig
	}
	client, err := newClient()
	if err != nil {
		log.Error("Kubernetes client unavailable; in-cluster configuration is required",
			"event", "client_error", "error", err.Error(), "exit_code", exitFailed, "git_commit", commit)
		return exitFailed
	}

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()
	return reconciler.New(client, cfg, log, now, commit).Run(ctx)
}

func utcTime(_ []string, a slog.Attr) slog.Attr {
	if a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
		return slog.String(slog.TimeKey, a.Value.Time().UTC().Format(time.RFC3339Nano))
	}
	return a
}
