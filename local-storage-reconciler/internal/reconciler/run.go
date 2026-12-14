// Package reconciler implements one pass over one StatefulSet: observe by
// name, decide with a pure function, and only in live mode re-read and send
// conditional deletes.
package reconciler

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/anthonys-automations/basic-services/local-storage-reconciler/internal/config"
	"github.com/anthonys-automations/basic-services/local-storage-reconciler/internal/kube"
)

type Reconciler struct {
	client      kubernetes.Interface
	cfg         config.Config
	log         *slog.Logger
	now         func() time.Time
	callTimeout time.Duration
	commit      string
}

// New returns a reconciler for one pass. commit is reported in the summary.
func New(client kubernetes.Interface, cfg config.Config, log *slog.Logger, now func() time.Time, commit string) *Reconciler {
	return &Reconciler{client: client, cfg: cfg, log: log, now: now, callTimeout: kube.CallTimeout, commit: commit}
}

// Run performs one pass and returns the process exit code: 0 for no-ops,
// dry-run reports and accepted actions, 1 for everything an operator must
// look at.
func (r *Reconciler) Run(ctx context.Context) int {
	start := r.now()
	obs, err := r.observe(ctx)
	if err != nil {
		r.logAPIFailure(ctx, err)
		return r.summary(ctx, start, Plan{Target: -1}, "api_failure", 1)
	}

	plan := Decide(r.cfg, obs)
	if plan.Set != nil {
		r.logDecision(ctx, start, *plan.Set)
	}
	for i, d := range plan.Decisions {
		if i != plan.Target {
			r.logDecision(ctx, start, d)
		}
	}
	code := plan.ExitCode(r.cfg.DryRun)
	if plan.Target < 0 {
		return r.summary(ctx, start, plan, "", code)
	}

	d, code := r.execute(ctx, plan)
	plan.Decisions[plan.Target] = d
	r.logDecision(ctx, start, d)
	return r.summary(ctx, start, plan, "", code)
}

// execute re-reads the world, requires the identical decision, then requests
// the PVC delete and, once that is accepted, the delete of the same pod. It
// never retries: any failure ends the pass and the next run re-observes.
func (r *Reconciler) execute(ctx context.Context, first Plan) (Decision, int) {
	d := first.Decisions[first.Target]
	stop := func(reason, detail, result string) (Decision, int) {
		d.Action, d.Reason, d.Detail, d.Result = Blocked, reason, detail, result
		return d, 1
	}

	fresh, err := r.observe(ctx)
	if err != nil {
		r.logAPIFailure(ctx, err)
		return stop("recheck_failed", err.Error(), "aborted")
	}
	plan := Decide(r.cfg, fresh)
	if diff := samePlan(first, plan); diff != "" {
		return stop("recheck_changed", diff, "aborted")
	}
	d = plan.Decisions[plan.Target]
	o := fresh.Ordinals[plan.Target]
	ns := r.cfg.Namespace
	core := r.client.CoreV1()

	if err := r.delete(ctx, "persistentvolumeclaims", o.ClaimName, o.Claim.UID, o.Claim.ResourceVersion,
		core.PersistentVolumeClaims(ns).Delete); err != nil {
		result := "rejected"
		if uncertain(err) {
			result = "uncertain"
		}
		return stop("pvc_delete_failed", err.Error(), result)
	}
	d.Action, d.Detail = DeleteRequested, "PVC delete accepted; this does not restore data"

	pod, err := get(ctx, r, "pods", ns, o.PodName, core.Pods(ns).Get)
	switch {
	case err != nil:
		r.logAPIFailure(ctx, err)
		d.Result = "pod_lookup_failed"
		return d, 1
	case pod == nil:
		d.Result = "pod_already_gone"
		return d, 0
	case pod.UID != o.Pod.UID:
		d.Result, d.Detail = "pod_replaced_not_deleted", "pod "+o.PodName+" now has uid "+string(pod.UID)+"; a replacement pod is never deleted"
		return d, 1
	case pod.DeletionTimestamp != nil:
		d.Result = "pod_already_terminating"
		return d, 0
	}
	o.Pod = pod
	if problem := podOwnershipProblem(r.cfg, fresh.Set, o); problem != "" {
		d.Result, d.Detail = "pod_changed_not_deleted", problem
		return d, 1
	}
	if err := r.delete(ctx, "pods", o.PodName, pod.UID, pod.ResourceVersion, core.Pods(ns).Delete); err != nil {
		d.Result, d.Detail = "pod_delete_failed", err.Error()
		return d, 1
	}
	d.Result = "pvc_and_pod_delete_accepted"
	return d, 0
}

// delete sends one DELETE with UID and resourceVersion preconditions and
// default graceful termination, and logs the request and its outcome.
func (r *Reconciler) delete(ctx context.Context, resource, name string, uid types.UID, rv string,
	fn func(context.Context, string, metav1.DeleteOptions) error) error {
	class := notSent
	err := ctx.Err()
	if err == nil {
		callCtx, cancel := context.WithTimeout(ctx, r.callTimeout)
		err = fn(callCtx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
		cancel()
		if err != nil {
			class = classify(err)
		}
	}
	attrs := []any{
		slog.String("event", "request"), slog.String("verb", "delete"),
		slog.String("namespace", r.cfg.Namespace), slog.String("resource", resource), slog.String("name", name),
		slog.String("precondition_uid", string(uid)), slog.String("precondition_resource_version", rv),
	}
	if err != nil {
		apiErr := &APIError{Verb: "delete", Resource: resource, Namespace: r.cfg.Namespace, Name: name, Class: class, Err: err}
		r.log.Log(ctx, slog.LevelError, "delete request", append(attrs, slog.String("result", apiErr.Class), slog.String("error", err.Error()))...)
		return apiErr
	}
	r.log.Log(ctx, slog.LevelWarn, "delete request", append(attrs, slog.String("result", "accepted"))...)
	return nil
}

// notSent classifies a delete skipped because the pass was already cancelled.
const notSent = "not_sent"

// uncertain reports whether a failed delete may still have been applied: the
// server rejected it outright only for these classes and other 4xx answers.
func uncertain(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return true
	}
	switch apiErr.Class {
	case notSent, "conflict", "forbidden", "unauthorized", "not_found", "throttled":
		return false
	}
	return !strings.HasPrefix(apiErr.Class, "http_4")
}

func (r *Reconciler) logDecision(ctx context.Context, start time.Time, d Decision) {
	if d.Result == "" {
		d.Result = defaultResult(d.Action)
	}
	attrs := []any{
		slog.String("event", "decision"),
		slog.String("namespace", r.cfg.Namespace), slog.String("statefulset", r.cfg.StatefulSetName),
		slog.Bool("dry_run", r.cfg.DryRun),
		slog.String("action", string(d.Action)), slog.String("reason", d.Reason), slog.String("result", d.Result),
	}
	if d.Ordinal >= 0 {
		e := d.Evidence
		attrs = append(attrs, slog.Int("ordinal", d.Ordinal),
			slog.String("pod", e.Pod), slog.String("pod_uid", e.PodUID),
			slog.String("pvc", e.Claim), slog.String("pvc_uid", e.ClaimUID),
			slog.String("pv", e.Volume), slog.String("pv_uid", e.VolumeUID),
			slog.String("node", e.Node), slog.String("node_uid", e.NodeUID),
			slog.String("pv_created", timestamp(e.VolumeCreated)), slog.String("node_created", timestamp(e.NodeCreated)))
	}
	if len(d.Gates) > 0 {
		attrs = append(attrs, slog.Any("gates", d.Gates))
	}
	if d.Detail != "" {
		attrs = append(attrs, slog.String("detail", d.Detail))
	}
	attrs = append(attrs, slog.Int64("elapsed_ms", r.now().Sub(start).Milliseconds()))
	r.log.Log(ctx, r.levelFor(d), "decision", attrs...)
}

func defaultResult(a Action) string {
	switch a {
	case Kept:
		return "noop"
	case WouldReplace:
		return "dry_run"
	case Blocked:
		return "blocked"
	}
	return "needs_operator"
}

// levelFor makes anything that fails the pass an error and anything that
// proposes or performs a replacement a warning.
func (r *Reconciler) levelFor(d Decision) slog.Level {
	switch {
	case d.Action == Kept:
		return slog.LevelInfo
	case d.Action == WouldReplace, d.Action == Blocked && r.cfg.DryRun && d.Result == "blocked":
		return slog.LevelWarn
	case d.Action == DeleteRequested && acceptedResults[d.Result]:
		return slog.LevelWarn
	}
	return slog.LevelError
}

// acceptedResults are the live outcomes that end the pass with exit 0.
var acceptedResults = map[string]bool{
	"pvc_and_pod_delete_accepted": true,
	"pod_already_gone":            true,
	"pod_already_terminating":     true,
}

func (r *Reconciler) logAPIFailure(ctx context.Context, err error) {
	attrs := []any{slog.String("event", "api_failure"), slog.String("error", err.Error())}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		attrs = append(attrs, slog.String("verb", apiErr.Verb), slog.String("resource", apiErr.Resource),
			slog.String("name", apiErr.Name), slog.String("class", apiErr.Class))
	}
	r.log.Log(ctx, slog.LevelError, "API request failed; no deletion initiated after it", attrs...)
}

func (r *Reconciler) summary(ctx context.Context, start time.Time, plan Plan, failure string, code int) int {
	counts := map[string]int{}
	if plan.Set != nil {
		counts[string(plan.Set.Action)]++
	}
	for _, d := range plan.Decisions {
		counts[string(d.Action)]++
	}
	result := failure
	if result == "" {
		result = "ok"
		if code != 0 {
			result = "needs_operator"
		}
	}
	level := slog.LevelInfo
	if code != 0 {
		level = slog.LevelError
	}
	r.log.Log(ctx, level, "summary",
		slog.String("event", "summary"),
		slog.String("namespace", r.cfg.Namespace), slog.String("statefulset", r.cfg.StatefulSetName),
		slog.Bool("dry_run", r.cfg.DryRun), slog.Bool("allow_single_replica", r.cfg.AllowSingleReplica),
		slog.Int("replicas", int(plan.Replicas)), slog.Any("actions", counts),
		slog.String("result", result), slog.Int("exit_code", code),
		slog.Int64("elapsed_ms", r.now().Sub(start).Milliseconds()),
		slog.String("git_commit", r.commit))
	return code
}

func timestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
