package tradebot

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	"github.com/ark-sys/freqtrade-operator/controllers/shared"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/resources"
)

// TestPlanConfigRollout covers what envtest can't show in a few seconds. All
// times are minutes from the change to the config "new", at 12:00 UTC.
func TestPlanConfigRollout(t *testing.T) {
	changedAt := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(minutes int) metav1.Time {
		return metav1.NewTime(changedAt.Add(time.Duration(minutes) * time.Minute))
	}

	type podTimes struct {
		created, started int
		restarts         int32
		waiting          bool
	}
	hourOld := &podTimes{created: -60, started: -60}
	tests := []struct {
		name string
		auto bool
		// template and running are what the StatefulSet has. An empty running is
		// one from an operator that didn't write it yet.
		template, running string
		// driftSince is when ConfigDrift became True.
		driftSince *int
		pod        *podTimes

		wantTemplate, wantRunning string
		wantDrift, wantRestarts   bool
		// wantRecorded is what Auto leaves on the StatefulSet before it is
		// applied. Under Manual that is wantRunning if it says "until".
		wantRecorded string
	}{
		{name: "the pod is from before the change", template: "old", running: "old", pod: hourOld,
			wantTemplate: "old", wantRunning: "old until 2026-01-01T12:00:00Z", wantDrift: true},
		{name: "a new pod", template: "old", running: "old until 2026-01-01T12:00:00Z",
			pod: &podTimes{created: 1, started: 2}, wantTemplate: "old", wantRunning: "new"},
		{name: "a new pod after two changes", template: "older", running: "old until 2026-01-01T11:00:00Z",
			pod: &podTimes{created: 1, started: 2}, wantTemplate: "older", wantRunning: "new"},
		{name: "a pod from between two changes", template: "old", running: "old until 2026-01-01T11:00:00Z",
			pod: &podTimes{created: -30, started: -30}, wantTemplate: "old",
			wantRunning: "old until 2026-01-01T11:00:00Z", wantDrift: true},
		{name: "a pod created in the second of the change", template: "old", running: "old",
			pod: &podTimes{created: 0, started: 1}, wantTemplate: "old",
			wantRunning: "old until 2026-01-01T12:00:00Z", wantDrift: true},
		{name: "a new pod that doesn't run yet", template: "old", running: "old until 2026-01-01T12:00:00Z",
			pod: &podTimes{created: 1, waiting: true}, wantTemplate: "old",
			wantRunning: "old until 2026-01-01T12:00:00Z", wantDrift: true},
		{name: "no pod, as with 0 replicas", template: "old", running: "old until 2026-01-01T12:00:00Z",
			wantTemplate: "old", wantRunning: "old until 2026-01-01T12:00:00Z", wantDrift: true},
		{name: "no pod, and the change is taken back", template: "new", running: "new until 2026-01-01T11:00:00Z",
			driftSince: ptr.To(-60), wantTemplate: "new", wantRunning: "new until 2026-01-01T11:00:00Z", wantDrift: true},
		{name: "no pod, and nothing to report before", template: "new", running: "new until 2026-01-01T11:00:00Z",
			wantTemplate: "new", wantRunning: "new until 2026-01-01T11:00:00Z"},
		{name: "the container restarted before the files were surely refreshed", template: "old", running: "old",
			pod: &podTimes{created: -60, started: 4, restarts: 1}, wantTemplate: "old",
			wantRunning: "old until 2026-01-01T12:00:00Z", wantDrift: true},
		{name: "the container restarted after that, as when its node reboots", template: "old", running: "old",
			pod: &podTimes{created: -60, started: 6, restarts: 1}, wantTemplate: "old", wantRunning: "new"},
		{name: "a slow first start in a pod from before the change", template: "old", running: "old",
			pod: &podTimes{created: -1, started: 60}, wantTemplate: "old",
			wantRunning: "old until 2026-01-01T12:00:00Z", wantDrift: true},
		{name: "a change taken back that the pod may have seen while it started", template: "new",
			running: "new until 2026-01-01T11:00:00Z", pod: &podTimes{created: -63, started: -62},
			wantTemplate: "new", wantRunning: "new until 2026-01-01T11:00:00Z", wantDrift: true},
		{name: "a change taken back that the pod never saw", template: "new", running: "new until 2026-01-01T11:00:00Z",
			pod: &podTimes{created: -120, started: -120}, wantTemplate: "new",
			wantRunning: "new until 2026-01-01T11:00:00Z"},
		{name: "nobody can tell what the annotation says", template: "old", running: "new until lunch", pod: hourOld,
			wantTemplate: "old", wantRunning: " until 2026-01-01T12:00:00Z", wantDrift: true},

		{name: "upgrade without drift", template: "new", pod: hourOld, wantTemplate: "new", wantRunning: "new"},
		{name: "upgrade with drift", template: "old", driftSince: ptr.To(0), pod: hourOld,
			wantTemplate: "old", wantRunning: "old until 2026-01-01T12:00:00Z", wantDrift: true},
		{name: "upgrade with drift that a restart has cured", template: "old", driftSince: ptr.To(0),
			pod: &podTimes{created: 1, started: 2}, wantTemplate: "old", wantRunning: "new"},
		{name: "upgrade, and the config from before a restart is back", template: "new", driftSince: ptr.To(-90),
			pod: hourOld, wantTemplate: "new", wantRunning: "new until 2026-01-01T10:30:00Z", wantDrift: true},

		{name: "Auto restarts an old pod", auto: true, template: "old", pod: hourOld, wantTemplate: "new",
			wantRunning: "new", wantRestarts: true, wantRecorded: "old until 2026-01-01T12:00:00Z"},
		{name: "Auto leaves a pod alone that already restarted", auto: true, template: "old",
			running: "old until 2026-01-01T12:00:00Z", pod: &podTimes{created: 1, started: 2},
			wantTemplate: "old", wantRunning: "new"},
		{name: "Auto restarts a pod whose template already has the hash", auto: true, template: "new", running: "old",
			pod: hourOld, wantTemplate: "new-1767268800", wantRunning: "new", wantRestarts: true,
			wantRecorded: "old until 2026-01-01T12:00:00Z"},
		{name: "Auto does that once", auto: true, template: "new-1767268800", running: "new", pod: hourOld,
			wantTemplate: "new-1767268800", wantRunning: "new"},
		{name: "Auto restarts a pod that saw a change which never got to its template", auto: true, template: "new",
			running: "new until 2026-01-01T11:00:00Z", pod: &podTimes{created: -30, started: -30},
			wantTemplate: "new-1767268800", wantRunning: "new", wantRestarts: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tradeBot := newTestTradeBot("my-bot", "my-strategy", "my-config", "trade")
			if tt.auto {
				tradeBot.Spec.UpdateStrategy = updateStrategyAuto
			}
			if tt.driftSince != nil {
				tradeBot.Status.Conditions = []metav1.Condition{{
					Type: freqtradev1alpha1.ConditionConfigDrift, Status: metav1.ConditionTrue,
					LastTransitionTime: at(*tt.driftSince),
				}}
			}
			sts := resources.BuildStatefulSet(*tradeBot, "image", "MyStrategy", resources.ConfigSecretName(tradeBot.Name),
				resources.StrategyConfigMapName(tradeBot.Name), "my-pvc", tt.template)
			if tt.running != "" {
				sts.Annotations = map[string]string{resources.RunningConfigAnnotation: tt.running}
			}
			builder := fake.NewClientBuilder().WithScheme(newWorkloadStatusScheme(t)).WithObjects(&sts)
			if tt.pod != nil {
				status := corev1.ContainerStatus{Name: "freqtrade", RestartCount: tt.pod.restarts}
				if tt.pod.waiting {
					status.State.Waiting = &corev1.ContainerStateWaiting{}
				} else {
					status.State.Running = &corev1.ContainerStateRunning{StartedAt: at(tt.pod.started)}
				}
				builder.WithObjects(&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "my-bot-0", Namespace: tradeBot.Namespace, CreationTimestamp: at(tt.pod.created),
					},
					Spec:   sts.Spec.Template.Spec,
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{status}},
				})
			}
			c := builder.Build()
			r := &Reconciler{Client: c, APIReader: c}

			got, err := r.planConfigRollout(context.Background(), tradeBot, "new", changedAt)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.templateHash != tt.wantTemplate {
				t.Errorf("got template hash %q, want %q", got.templateHash, tt.wantTemplate)
			}
			if got.running.String() != tt.wantRunning {
				t.Errorf("got running config %q, want %q", got.running, tt.wantRunning)
			}
			if got.drift != tt.wantDrift || got.restarts != tt.wantRestarts {
				t.Errorf("got drift=%v restarts=%v, want %v and %v", got.drift, got.restarts, tt.wantDrift, tt.wantRestarts)
			}

			recorded := tt.running
			if tt.wantRecorded != "" {
				recorded = tt.wantRecorded
			} else if strings.Contains(tt.wantRunning, " until ") {
				recorded = tt.wantRunning
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(&sts), &sts); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if annotation := sts.Annotations[resources.RunningConfigAnnotation]; annotation != recorded {
				t.Errorf("got annotation %q on the StatefulSet, want %q", annotation, recorded)
			}
			if want := recorded != "" || tt.wantRunning != tt.wantTemplate; got.annotated != want {
				t.Errorf("got annotated=%v, want %v", got.annotated, want)
			}
		})
	}

	t.Run("no StatefulSet yet", func(t *testing.T) {
		r := &Reconciler{APIReader: fake.NewClientBuilder().WithScheme(newWorkloadStatusScheme(t)).Build()}
		got, err := r.planConfigRollout(
			context.Background(), newTestTradeBot("my-bot", "my-strategy", "my-config", "trade"), "new", changedAt)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := (configRollout{templateHash: "new", running: runningConfig{hash: "new"}}); got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})
}

func TestLastChanged(t *testing.T) {
	early, late := metav1.Unix(1000, 0), metav1.Unix(2000, 0)
	object := func(entries ...metav1.ManagedFieldsEntry) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{ManagedFields: entries}}
	}
	ours := func(changedAt metav1.Time) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{
			Manager: shared.FieldOwner, Operation: metav1.ManagedFieldsOperationApply, Time: &changedAt,
		}
	}
	theirs := metav1.ManagedFieldsEntry{
		Manager: "kubectl-annotate", Operation: metav1.ManagedFieldsOperationUpdate, Time: &late,
	}

	if got := lastChanged(object(ours(early), theirs), object(ours(early))); !got.Equal(early.Time) {
		t.Errorf("got %v, want the operator's own change at %v", got, early)
	}
	if got := lastChanged(object(ours(early)), object(ours(late))); !got.Equal(late.Time) {
		t.Errorf("got %v, want the later change at %v", got, late)
	}
	if got := lastChanged(object(ours(late)), object(theirs)); time.Since(got) > time.Minute {
		t.Errorf("got %v for an object nobody can date, want now", got)
	}
}
