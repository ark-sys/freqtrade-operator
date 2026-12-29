package tradebot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	freqtradev1beta1 "github.com/ark-sys/freqtrade-operator/api/v1beta1"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/botclient"
)

// This file covers P4-4: spec.state reconciliation. reconcileStateChange
// (the part that actually calls botclient.Start/Stop) is unit-tested here
// directly against an httptest.Server, the same way poll/pollWithClient
// already are (see reconcileState's own doc comment on why) - a real
// bot's base URL is in-cluster DNS, unreachable from a unit test. The
// "never call an unreachable bot" skip path is instead covered against
// the real envtest suite below, since it only depends on the
// BotReachable condition already being observable there (BotPoller
// itself never runs in this suite - see suite_test.go - so BotReachable
// stays unset for every fixture here, which is exactly the unreachable
// case).

func newStateTestTradeBot(name string) *freqtradev1alpha1.TradeBot {
	return &freqtradev1alpha1.TradeBot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "trading"},
	}
}

// betaMirrorOf returns an empty v1beta1.TradeBot sharing alpha's name and
// namespace. patchTradeBotStatus (P4-4) always operates through v1beta1,
// which a real apiserver's CRD conversion transparently backs with this
// same stored object; the fake client has no such conversion and tracks
// each version as an entirely separate object, so any fake-client test
// exercising a patchTradeBotStatus call site must seed this mirror
// alongside the v1alpha1 fixture itself - otherwise the internal Get 404s,
// the whole patch is silently skipped, and the fixture's status never
// changes.
func betaMirrorOf(alpha *freqtradev1alpha1.TradeBot) *freqtradev1beta1.TradeBot {
	return &freqtradev1beta1.TradeBot{
		ObjectMeta: metav1.ObjectMeta{Name: alpha.Name, Namespace: alpha.Namespace},
	}
}

func TestReconcileStateChange_IssuesStopSuccessfully(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/stop" || r.Method != http.MethodPost {
			t.Errorf("expected POST /api/v1/stop, got %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"status":"stopping trader ..."}`))
	}))
	defer srv.Close()

	scheme := newWorkloadStatusScheme(t)
	tradeBot := newStateTestTradeBot("my-bot")
	tradeBotBeta := betaMirrorOf(tradeBot)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(tradeBot, tradeBotBeta).
		WithStatusSubresource(tradeBot, tradeBotBeta).
		Build()
	recorder := record.NewFakeRecorder(10)
	r := &Reconciler{Client: c, Recorder: recorder}

	botClient := botclient.New(srv.URL, "", "")
	requeue, err := r.reconcileStateChange(
		context.Background(), tradeBot, botClient, freqtradev1beta1.TradeBotStateStopped,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if requeue <= 0 {
		t.Error("expected a non-zero requeue duration after issuing a state change")
	}

	// patchTradeBotStatus mutates tradeBot.Status in place before persisting
	// it through v1beta1 (see betaMirrorOf's doc comment), so the caller's
	// own pointer already reflects the write - no need to (and, since a
	// fresh v1alpha1 Get wouldn't see a v1beta1-routed write against a fake
	// client anyway, no ability to) re-fetch it here.
	cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
	if cond == nil {
		t.Fatal("expected a StateReconciled condition")
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != freqtradev1alpha1.ReasonStateChangePending {
		t.Errorf("expected StateReconciled=False/StateChangePending, got %s/%s", cond.Status, cond.Reason)
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "Normal") || !strings.Contains(event, "BotStopped") {
			t.Errorf("expected a Normal BotStopped event, got %q", event)
		}
	default:
		t.Error("expected a BotStopped event to be recorded, got none")
	}
}

func TestReconcileStateChange_IssuesStartSuccessfully(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/start" || r.Method != http.MethodPost {
			t.Errorf("expected POST /api/v1/start, got %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"status":"starting trader ..."}`))
	}))
	defer srv.Close()

	scheme := newWorkloadStatusScheme(t)
	tradeBot := newStateTestTradeBot("my-bot")
	tradeBotBeta := betaMirrorOf(tradeBot)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(tradeBot, tradeBotBeta).
		WithStatusSubresource(tradeBot, tradeBotBeta).
		Build()
	recorder := record.NewFakeRecorder(10)
	r := &Reconciler{Client: c, Recorder: recorder}

	botClient := botclient.New(srv.URL, "", "")
	requeue, err := r.reconcileStateChange(
		context.Background(), tradeBot, botClient, freqtradev1beta1.TradeBotStateRunning,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if requeue <= 0 {
		t.Error("expected a non-zero requeue duration after issuing a state change")
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "Normal") || !strings.Contains(event, "BotStarted") {
			t.Errorf("expected a Normal BotStarted event, got %q", event)
		}
	default:
		t.Error("expected a BotStarted event to be recorded, got none")
	}
}

func TestReconcileStateChange_RecordsFailureWhenCallErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	scheme := newWorkloadStatusScheme(t)
	tradeBot := newStateTestTradeBot("my-bot")
	tradeBotBeta := betaMirrorOf(tradeBot)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(tradeBot, tradeBotBeta).
		WithStatusSubresource(tradeBot, tradeBotBeta).
		Build()
	recorder := record.NewFakeRecorder(10)
	r := &Reconciler{Client: c, Recorder: recorder}

	botClient := botclient.New(srv.URL, "", "")
	requeue, err := r.reconcileStateChange(
		context.Background(), tradeBot, botClient, freqtradev1beta1.TradeBotStateStopped,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if requeue != 0 {
		t.Errorf("expected no requeue override when the call itself fails, got %v", requeue)
	}

	// See the mirror-image assertion in TestReconcileStateChange_IssuesStopSuccessfully:
	// tradeBot.Status is already the post-patch value in memory.
	cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
	if cond == nil {
		t.Fatal("expected a StateReconciled condition")
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != freqtradev1alpha1.ReasonStateChangeFailed {
		t.Errorf("expected StateReconciled=False/StateChangeFailed, got %s/%s", cond.Status, cond.Reason)
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "Warning") || !strings.Contains(event, "BotStateChangeFailed") {
			t.Errorf("expected a Warning BotStateChangeFailed event, got %q", event)
		}
	default:
		t.Error("expected a BotStateChangeFailed event to be recorded, got none")
	}
}

func polledBot(state string, at metav1.Time) *freqtradev1beta1.BotStatus {
	return &freqtradev1beta1.BotStatus{State: state, LastPollTime: &at}
}

// TestReconcileState_StopSentSincePoll: after a stop call, what the last poll
// saw is outdated. Without a TradeBotConfig a call ends in StateChangeFailed
// before it is made, which is how this test tells that there would be one.
func TestReconcileState_StopSentSincePoll(t *testing.T) {
	const stopped, running = freqtradev1beta1.TradeBotStateStopped, freqtradev1beta1.TradeBotStateRunning
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/not-there") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	firstPoll := metav1.NewTime(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	for _, tt := range []struct {
		name       string
		calls      []string
		startFails bool
		nextPoll   string
		desired    string
		wantReason string
	}{
		{name: "no second stop for the same poll", calls: []string{stopped}, desired: stopped,
			wantReason: freqtradev1alpha1.ReasonStateChangePending},
		{name: "another stop if the next poll still sees it running", calls: []string{stopped}, nextPoll: "running",
			desired: stopped, wantReason: freqtradev1alpha1.ReasonStateChangeFailed},
		{name: "confirmed by the next poll", calls: []string{stopped}, nextPoll: "stopped",
			desired: stopped, wantReason: freqtradev1alpha1.ReasonAsExpected},
		{name: "back to Running before the next poll: start it", calls: []string{stopped}, desired: running,
			wantReason: freqtradev1alpha1.ReasonStateChangeFailed},
		{name: "started again", calls: []string{stopped, running}, desired: running,
			wantReason: freqtradev1alpha1.ReasonAsExpected},
		{name: "the start failed: try again", calls: []string{stopped, running}, startFails: true, desired: running,
			wantReason: freqtradev1alpha1.ReasonStateChangeFailed},
		{name: "paused by hand, should run: leave it", nextPoll: "paused", desired: running,
			wantReason: freqtradev1alpha1.ReasonBotNotRunning},
		{name: "in an unknown state, should run: leave it", nextPoll: "unknown", desired: running,
			wantReason: freqtradev1alpha1.ReasonBotNotRunning},
		{name: "stopped, should run: start it", nextPoll: "stopped", desired: running,
			wantReason: freqtradev1alpha1.ReasonStateChangeFailed},
		{name: "paused, should be stopped: stop it", nextPoll: "paused", desired: stopped,
			wantReason: freqtradev1alpha1.ReasonStateChangeFailed},
		{name: "in an unknown state, should be stopped: stop it", nextPoll: "unknown", desired: stopped,
			wantReason: freqtradev1alpha1.ReasonStateChangeFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newWorkloadStatusScheme(t)
			tradeBot := newStateTestTradeBot("my-stopped-bot")
			beta := betaMirrorOf(tradeBot)
			beta.Status.Bot = polledBot("running", firstPoll)
			beta.Status.Conditions = []metav1.Condition{{
				Type: freqtradev1alpha1.ConditionBotReachable, Status: metav1.ConditionTrue,
				Reason: freqtradev1alpha1.ReasonAsExpected, LastTransitionTime: firstPoll,
			}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tradeBot, beta).WithStatusSubresource(beta).Build()
			r := &Reconciler{Client: c}
			copyTradeBotStatusFromBeta(tradeBot, beta)

			for _, state := range tt.calls {
				url := srv.URL
				if state == running && tt.startFails {
					url += "/not-there"
				}
				if _, err := r.reconcileStateChange(ctx, tradeBot, botclient.New(url, "", ""), state); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if tt.nextPoll != "" {
				at := metav1.NewTime(firstPoll.Add(time.Minute))
				tradeBot.Status.Bot = &freqtradev1alpha1.BotStatus{State: tt.nextPoll, LastPollTime: &at}
			}
			beta.Spec.State = tt.desired
			if _, err := r.reconcileState(ctx, tradeBot, beta); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
			if cond == nil || cond.Reason != tt.wantReason {
				t.Errorf("expected StateReconciled with reason %s, got %+v", tt.wantReason, cond)
			}
		})
	}
}

// TestFailReconcile_EnforcesStop: a call shows up as StateChangeFailed here
// too, see TestReconcileState_StopSentSincePoll.
func TestFailReconcile_EnforcesStop(t *testing.T) {
	const stopped, running = freqtradev1beta1.TradeBotStateStopped, freqtradev1beta1.TradeBotStateRunning
	polledAt := metav1.NewTime(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	for _, tt := range []struct {
		name       string
		desired    string
		observed   string
		deleted    bool
		generation int64
		wantCall   bool
	}{
		{name: "should be stopped", desired: stopped, observed: stateRunning, generation: 2, wantCall: true},
		{name: "being deleted", desired: stopped, observed: stateRunning, generation: 2, deleted: true},
		{name: "spec.state from an outdated cache", desired: stopped, observed: stateRunning, generation: 1},
		{name: "should run, stopped by hand", desired: running, observed: stateStopped, generation: 2},
		{name: "stored before spec.state existed", observed: stateStopped, generation: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newWorkloadStatusScheme(t)
			tradeBot := newStateTestTradeBot("my-bot")
			tradeBot.Generation = 2
			beta := betaMirrorOf(tradeBot)
			beta.Generation = tt.generation
			beta.Spec.State = tt.desired
			beta.Status.Bot = polledBot(tt.observed, polledAt)
			beta.Status.Conditions = []metav1.Condition{{
				Type: freqtradev1alpha1.ConditionBotReachable, Status: metav1.ConditionTrue,
				Reason: freqtradev1alpha1.ReasonAsExpected, LastTransitionTime: polledAt,
			}}
			if tt.deleted {
				beta.DeletionTimestamp, beta.Finalizers = &polledAt, []string{BotFinalizer}
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(beta).WithStatusSubresource(beta).Build()
			r := &Reconciler{Client: c}

			failure := errors.New("no such Strategy")
			_, err := r.failReconcile(context.Background(), tradeBot, freqtradev1alpha1.ConditionConfigResolved,
				freqtradev1alpha1.ReasonReferenceNotFound, failure.Error(), failure)
			if !errors.Is(err, failure) {
				t.Errorf("expected the failure to be returned, got %v", err)
			}
			ready := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionReady)
			if ready == nil || ready.Reason != freqtradev1alpha1.ReasonReferenceNotFound {
				t.Errorf("expected Ready to report the failure, got %+v", ready)
			}
			cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
			if called := cond != nil; called != tt.wantCall {
				t.Errorf("expected a call: %v, got StateReconciled %+v", tt.wantCall, cond)
			}
		})
	}
}

// TestWritePollResult_StateReconciled: a poll result updates the condition for
// a bot that should be Running. Whether one that should be Stopped has been told
// to stop, or why a start failed, is not in it.
func TestWritePollResult_StateReconciled(t *testing.T) {
	const stopped, running = freqtradev1beta1.TradeBotStateStopped, freqtradev1beta1.TradeBotStateRunning
	for _, tt := range []struct {
		name    string
		desired string
		before  string
		polled  string
		want    string
	}{
		{"should be stopped: the reconciler's business", stopped, freqtradev1alpha1.ReasonStateChangePending,
			stateRunning, freqtradev1alpha1.ReasonStateChangePending},
		{"started", running, freqtradev1alpha1.ReasonStateChangePending,
			stateRunning, freqtradev1alpha1.ReasonAsExpected},
		{"stopped since", running, freqtradev1alpha1.ReasonAsExpected,
			stateStopped, freqtradev1alpha1.ReasonBotNotRunning},
		{"the start failed", running, freqtradev1alpha1.ReasonStateChangeFailed,
			stateStopped, freqtradev1alpha1.ReasonStateChangeFailed},
		{"the start failed, but it runs", running, freqtradev1alpha1.ReasonStateChangeFailed,
			stateRunning, freqtradev1alpha1.ReasonAsExpected},
		{"the start failed, and it is paused", running, freqtradev1alpha1.ReasonStateChangeFailed,
			statePaused, freqtradev1alpha1.ReasonBotNotRunning},
		{"the start failed, and it is gone", running, freqtradev1alpha1.ReasonStateChangeFailed,
			"", freqtradev1alpha1.ReasonBotUnreachable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tradeBot := newStateTestTradeBot("my-bot")
			beta := betaMirrorOf(tradeBot)
			beta.Spec.State = tt.desired
			beta.Status.Conditions = []metav1.Condition{{
				Type: freqtradev1alpha1.ConditionStateReconciled, Status: metav1.ConditionFalse,
				Reason: tt.before, LastTransitionTime: metav1.Now(),
			}}
			c := fake.NewClientBuilder().WithScheme(newWorkloadStatusScheme(t)).
				WithObjects(beta).WithStatusSubresource(beta).Build()
			fresh, reachable := &freqtradev1alpha1.BotStatus{State: tt.polled}, metav1.Condition{
				Type: freqtradev1alpha1.ConditionBotReachable, Status: metav1.ConditionTrue,
				Reason: freqtradev1alpha1.ReasonAsExpected,
			}
			if tt.polled == "" {
				fresh, reachable = nil, unreachableCondition(
					tradeBot, freqtradev1alpha1.ReasonConnectionRefused, errors.New("connection refused"))
			}
			if err := writePollResult(context.Background(), c, tradeBot, fresh, reachable, metav1.Now()); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
			if tradeBot.Status.Bot.State != tt.polled || cond.Reason != tt.want {
				t.Errorf("got state %q and StateReconciled %+v, want reason %s", tradeBot.Status.Bot.State, cond, tt.want)
			}
		})
	}
}

func TestStoppedBotPolled(t *testing.T) {
	const stopped, running = freqtradev1beta1.TradeBotStateStopped, freqtradev1beta1.TradeBotStateRunning
	first := metav1.NewTime(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	next := metav1.NewTime(first.Add(time.Minute))
	const reachable, unreachable = metav1.ConditionTrue, metav1.ConditionFalse

	for _, tt := range []struct {
		name       string
		spec       string
		at         metav1.Time
		reachable  metav1.ConditionStatus
		state      string
		reconciled string
		want       bool
	}{
		{"seen running", stopped, next, reachable, "running", freqtradev1alpha1.ReasonAsExpected, true},
		{"seen paused", stopped, next, reachable, "paused", freqtradev1alpha1.ReasonAsExpected, true},
		{"still running after a stop call", stopped, next, reachable, "running",
			freqtradev1alpha1.ReasonStateChangePending, true},
		{"running, but no new poll", stopped, first, reachable, "running",
			freqtradev1alpha1.ReasonStateChangePending, false},
		{"stop confirmed", stopped, next, reachable, "stopped", freqtradev1alpha1.ReasonStateChangePending, true},
		{"still stopped", stopped, next, reachable, "stopped", freqtradev1alpha1.ReasonAsExpected, false},
		{"no longer reachable", stopped, next, unreachable, "stopped", freqtradev1alpha1.ReasonAsExpected, true},
		{"still unreachable", stopped, next, unreachable, "stopped", freqtradev1alpha1.ReasonBotUnreachable, false},
		{"never reconciled", stopped, next, reachable, "stopped", "", true},
		// These would start a bot that somebody stopped by hand.
		{"should run, seen stopped", running, next, reachable, "stopped", freqtradev1alpha1.ReasonAsExpected, false},
		{"should run, back after a restart", running, next, reachable, "stopped",
			freqtradev1alpha1.ReasonBotUnreachable, false},
		{"stored before spec.state existed", "", next, reachable, "stopped", freqtradev1alpha1.ReasonAsExpected, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := &freqtradev1beta1.TradeBot{Spec: freqtradev1beta1.TradeBotSpec{State: tt.spec}}
			before.Status.Bot = polledBot("stopped", first)
			after := before.DeepCopy()
			after.Status.Bot = polledBot(tt.state, tt.at)
			after.Status.Conditions = []metav1.Condition{
				{Type: freqtradev1alpha1.ConditionBotReachable, Status: tt.reachable},
			}
			if tt.reconciled != "" {
				status := metav1.ConditionFalse
				if tt.reconciled == freqtradev1alpha1.ReasonAsExpected {
					status = metav1.ConditionTrue
				}
				after.Status.Conditions = append(after.Status.Conditions, metav1.Condition{
					Type: freqtradev1alpha1.ConditionStateReconciled, Status: status, Reason: tt.reconciled,
				})
			}
			if got := stoppedBotPolled.Update(ctrlevent.UpdateEvent{ObjectOld: before, ObjectNew: after}); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// The poller doesn't run in this suite. These specs write poll results the way
// it does, and change nothing else.
var _ = Describe("a poll result", func() {
	const (
		quiet          = 3 * time.Second
		eventuallyPoll = 250 * time.Millisecond
	)

	// poll records that the bot was seen in state, or not reached at all.
	poll := func(ctx context.Context, key types.NamespacedName, state string) {
		GinkgoHelper()
		var tradeBot freqtradev1alpha1.TradeBot
		Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
		// Stored in seconds, and these polls come faster than real ones.
		at := metav1.Now()
		if bot := tradeBot.Status.Bot; bot != nil && bot.LastPollTime != nil {
			at = metav1.NewTime(bot.LastPollTime.Add(time.Minute))
		}
		fresh, reachable := &freqtradev1alpha1.BotStatus{State: state}, metav1.Condition{
			Type: freqtradev1alpha1.ConditionBotReachable, Status: metav1.ConditionTrue,
			Reason: freqtradev1alpha1.ReasonAsExpected,
		}
		if state == "" {
			fresh, reachable = nil, unreachableCondition(
				&tradeBot, freqtradev1alpha1.ReasonConnectionRefused, errors.New("connection refused"))
		}
		Expect(writePollResult(ctx, testReconciler.Client, &tradeBot, fresh, reachable, at)).To(Succeed())
	}
	stateReconciled := func(ctx context.Context, key types.NamespacedName) func(Gomega) string {
		return func(g Gomega) string {
			var tradeBot freqtradev1beta1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
			g.Expect(cond).NotTo(BeNil())
			return cond.Reason
		}
	}
	// calls counts the start or stop calls. No bot answers in envtest, so each
	// of them ends in an event that says it failed.
	calls := func(ctx context.Context, key types.NamespacedName, action string) func(Gomega) int {
		return func(g Gomega) int {
			var events corev1.EventList
			g.Expect(k8sClient.List(ctx, &events, client.InNamespace(key.Namespace))).To(Succeed())
			n := 0
			for _, e := range events.Items {
				if e.InvolvedObject.Name == key.Name && strings.HasPrefix(e.Message, "Failed to "+action+" bot") {
					n += int(max(e.Count, 1))
				}
			}
			return n
		}
	}
	phase := func(ctx context.Context, key types.NamespacedName) func(Gomega) string {
		return func(g Gomega) string {
			var tradeBot freqtradev1beta1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			return tradeBot.Status.Phase
		}
	}
	setReady := func(ctx context.Context, key types.NamespacedName, ready int32, wantPhase string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			var sts appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
			sts.Status.ReadyReplicas = ready
			g.Expect(k8sClient.Status().Update(ctx, &sts)).To(Succeed())
		}).Should(Succeed())
		Eventually(phase(ctx, key)).WithPolling(eventuallyPoll).Should(Equal(wantPhase))
	}
	setState := func(ctx context.Context, key types.NamespacedName, state string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			var tradeBot freqtradev1beta1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			tradeBot.Spec.State = state
			g.Expect(k8sClient.Update(ctx, &tradeBot)).To(Succeed())
		}).Should(Succeed())
	}
	createStoppedBot := func(ctx context.Context, name string) types.NamespacedName {
		GinkgoHelper()
		key := createRunningBot(ctx, name)
		poll(ctx, key, "stopped")
		setState(ctx, key, freqtradev1beta1.TradeBotStateStopped)
		Eventually(stateReconciled(ctx, key)).WithPolling(eventuallyPoll).Should(Equal(freqtradev1alpha1.ReasonAsExpected))
		return key
	}

	It("gets a stopped bot that runs again stopped, once per poll", func(ctx SpecContext) {
		key := createStoppedBot(ctx, "polled-running")
		// The pod restarts.
		setReady(ctx, key, 0, "Pending")
		setReady(ctx, key, 1, "Running")
		Expect(calls(ctx, key, "stop")(Default)).To(BeZero())

		poll(ctx, key, "running")
		Eventually(calls(ctx, key, "stop")).WithPolling(eventuallyPoll).Should(Equal(1))
		Eventually(stateReconciled(ctx, key)).WithPolling(eventuallyPoll).
			Should(Equal(freqtradev1alpha1.ReasonStateChangeFailed))

		By("reconciling it for another reason before the next poll")
		setReady(ctx, key, 0, "Pending")
		setReady(ctx, key, 1, "Running")
		Consistently(calls(ctx, key, "stop")).WithTimeout(quiet).WithPolling(eventuallyPoll).Should(Equal(1))

		poll(ctx, key, "running")
		Eventually(calls(ctx, key, "stop")).WithPolling(eventuallyPoll).Should(Equal(2))
		poll(ctx, key, "stopped")
		Eventually(stateReconciled(ctx, key)).WithPolling(eventuallyPoll).Should(Equal(freqtradev1alpha1.ReasonAsExpected))
	})

	It("gets a stopped bot stopped that was unreachable first", func(ctx SpecContext) {
		key := createStoppedBot(ctx, "polled-unreachable")
		poll(ctx, key, "")
		Eventually(stateReconciled(ctx, key)).WithPolling(eventuallyPoll).
			Should(Equal(freqtradev1alpha1.ReasonBotUnreachable))
		poll(ctx, key, "")
		Consistently(calls(ctx, key, "stop")).WithTimeout(quiet).WithPolling(eventuallyPoll).Should(BeZero())

		// Also when the v1alpha1 watch, which the spec comes from, is late.
		testWatchGate.hold(&freqtradev1alpha1.TradeBot{})
		poll(ctx, key, "running")
		Eventually(calls(ctx, key, "stop")).WithPolling(eventuallyPoll).Should(Equal(1))
	})

	It("doesn't keep a bot stopped that is set back to Running before the next one", func(ctx SpecContext) {
		key := createStoppedBot(ctx, "polled-back-to-running")
		poll(ctx, key, "running")
		Eventually(calls(ctx, key, "stop")).WithPolling(eventuallyPoll).Should(Equal(1))
		setState(ctx, key, freqtradev1beta1.TradeBotStateRunning)
		Eventually(calls(ctx, key, "start")).WithPolling(eventuallyPoll).Should(BeNumerically(">=", 1))

		// Nothing repeats the start that failed, so the next poll must not hide it.
		poll(ctx, key, "stopped")
		Expect(stateReconciled(ctx, key)(Default)).To(Equal(freqtradev1alpha1.ReasonStateChangeFailed))
	})

	// Whatever is missing, the bot runs on with the config it was started with.
	DescribeTable("gets a stopped bot stopped that can't be reconciled",
		func(ctx SpecContext, name, reason string, missing client.Object) {
			key := createStoppedBot(ctx, name)
			if secret, ok := missing.(*corev1.Secret); ok {
				secret.StringData = map[string]string{"user": "me", "password": "secret"}
				Expect(k8sClient.Create(ctx, secret)).To(Succeed())
				Expect(k8sClient.Patch(ctx, newTestTradeBotConfig(name), client.RawPatch(types.MergePatchType,
					[]byte(`{"spec":{"apiServer":{"secretRef":"`+secret.Name+`"}}}`)))).To(Succeed())
				Eventually(func(g Gomega) {
					var config corev1.Secret
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-config", Namespace: key.Namespace}, &config)).
						To(Succeed())
					g.Expect(string(config.Data["config.json"])).To(ContainSubstring(`"username": "me"`))
				}).WithPolling(eventuallyPoll).Should(Succeed())
			}
			Expect(k8sClient.Delete(ctx, missing)).To(Succeed())

			failed := func(g Gomega) string {
				var tradeBot freqtradev1beta1.TradeBot
				g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
				cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionReady)
				g.Expect(cond).NotTo(BeNil())
				return cond.Reason
			}
			poll(ctx, key, "running")
			Eventually(calls(ctx, key, "stop")).WithPolling(eventuallyPoll).Should(Equal(1))
			Expect(failed(Default)).To(Equal(reason))
			// Failed reconciles are retried all the time.
			Consistently(calls(ctx, key, "stop")).WithTimeout(quiet).WithPolling(eventuallyPoll).Should(Equal(1))

			poll(ctx, key, "running")
			Eventually(calls(ctx, key, "stop")).WithPolling(eventuallyPoll).Should(Equal(2))
			poll(ctx, key, "stopped")
			Eventually(stateReconciled(ctx, key)).WithPolling(eventuallyPoll).Should(Equal(freqtradev1alpha1.ReasonAsExpected))
			Expect(failed(Default)).To(Equal(reason))
		},
		Entry("because its Strategy is missing", "polled-no-strategy", freqtradev1alpha1.ReasonReferenceNotFound,
			newTestStrategy("polled-no-strategy")),
		Entry("because its TradeBotConfig is missing", "polled-no-config", freqtradev1alpha1.ReasonReferenceNotFound,
			newTestTradeBotConfig("polled-no-config")),
		Entry("because the Secret with its API credentials is missing", "polled-no-secret",
			freqtradev1alpha1.ReasonSecretMissing,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "polled-no-secret-api", Namespace: testNamespace}}),
	)

	It("doesn't start a bot because it can't be reconciled", func(ctx SpecContext) {
		key := createRunningBot(ctx, "polled-running-no-strategy")
		poll(ctx, key, "stopped")
		Expect(k8sClient.Delete(ctx, newTestStrategy(key.Name))).To(Succeed())
		Eventually(phase(ctx, key)).WithPolling(eventuallyPoll).Should(Equal("Error"))
		Consistently(calls(ctx, key, "start")).WithTimeout(quiet).WithPolling(eventuallyPoll).Should(BeZero())
	})

	// Unless a bot has to be kept stopped, nobody looks at it without its
	// TradeBotConfig. If a poll did and found it stopped, the reconcile that comes
	// with the new TradeBotConfig would start it.
	It("doesn't start a bot that somebody stopped while its TradeBotConfig was missing", func(ctx SpecContext) {
		key := createRunningBot(ctx, "polled-config-back")
		poll(ctx, key, "running")
		Expect(k8sClient.Delete(ctx, newTestTradeBotConfig(key.Name))).To(Succeed())
		Eventually(phase(ctx, key)).WithPolling(eventuallyPoll).Should(Equal("Error"))

		var tradeBot freqtradev1alpha1.TradeBot
		Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
		found := "stopped"
		if _, _, _, err := resolveCredentials(ctx, testReconciler.Client, &tradeBot); err != nil {
			found = "" // The poller can't log in.
		}
		poll(ctx, key, found)
		Expect(stateReconciled(ctx, key)(Default)).To(Equal(freqtradev1alpha1.ReasonBotUnreachable))

		Expect(k8sClient.Create(ctx, newTestTradeBotConfig(key.Name))).To(Succeed())
		Eventually(phase(ctx, key)).WithPolling(eventuallyPoll).Should(Equal("Running"))
		Consistently(calls(ctx, key, "start")).WithTimeout(quiet).WithPolling(eventuallyPoll).Should(BeZero())
	})

	It("gets a paused bot stopped", func(ctx SpecContext) {
		key := createStoppedBot(ctx, "polled-paused-stop")
		poll(ctx, key, "paused")
		Eventually(calls(ctx, key, "stop")).WithPolling(eventuallyPoll).Should(Equal(1))
	})

	DescribeTable("leaves a bot alone that should run and isn't stopped", func(ctx SpecContext, name, state string) {
		key := createRunningBot(ctx, name)
		poll(ctx, key, state)
		Eventually(stateReconciled(ctx, key)).WithPolling(eventuallyPoll).
			Should(Equal(freqtradev1alpha1.ReasonBotNotRunning))
		// Reconciles start a stopped bot, but not this one.
		setReady(ctx, key, 0, "Pending")
		setReady(ctx, key, 1, "Running")
		Consistently(calls(ctx, key, "start")).WithTimeout(quiet).WithPolling(eventuallyPoll).Should(BeZero())
		Expect(stateReconciled(ctx, key)(Default)).To(Equal(freqtradev1alpha1.ReasonBotNotRunning))
	},
		Entry("because somebody paused it", "polled-paused", "paused"),
		Entry("because freqtrade reports a state we don't know", "polled-unknown", "unknown"),
	)

	It("is stored whatever freqtrade calls its state", func(ctx SpecContext) {
		key := createRunningBot(ctx, "polled-new-word")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case pathShowConfig:
				_, _ = w.Write([]byte(`{"state":"reload_config","dry_run":true}`))
			case pathCount:
				_, _ = w.Write([]byte(`{"current":2,"max":5}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		DeferCleanup(srv.Close)
		var tradeBot freqtradev1alpha1.TradeBot
		Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
		fresh, reachable, _ := pollWithClient(ctx, botclient.New(srv.URL, "", ""), &tradeBot)
		Expect(writePollResult(ctx, testReconciler.Client, &tradeBot, fresh, reachable, metav1.Now())).To(Succeed())

		Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
		Expect(tradeBot.Status.Bot.State).To(Equal("unknown"))
		Expect(tradeBot.Status.Bot.LastPollError).To(ContainSubstring("reload_config"))
		Expect(tradeBot.Status.Bot.OpenTrades).To(HaveValue(Equal(2)))
	})

	// Nothing reconciles such a bot, because that would start it. So the poll
	// result has to say itself whether the bot does what spec.state says.
	It("says so about a stopped bot that should be running, but doesn't start it", func(ctx SpecContext) {
		key := createRunningBot(ctx, "polled-by-hand")
		for _, tt := range []struct{ state, reason string }{
			{"running", freqtradev1alpha1.ReasonAsExpected},
			{"stopped", freqtradev1alpha1.ReasonBotNotRunning},
			{"", freqtradev1alpha1.ReasonBotUnreachable},
			{"stopped", freqtradev1alpha1.ReasonBotNotRunning},
			{"running", freqtradev1alpha1.ReasonAsExpected},
		} {
			poll(ctx, key, tt.state)
			Eventually(stateReconciled(ctx, key)).WithPolling(eventuallyPoll).Should(Equal(tt.reason))
			Consistently(calls(ctx, key, "start")).WithTimeout(quiet).WithPolling(eventuallyPoll).Should(BeZero())
		}
	})

	It("says so about a bot that comes back stopped after a restart, but doesn't start it", func(ctx SpecContext) {
		key := createRunningBot(ctx, "polled-restarted")
		poll(ctx, key, "running")
		setReady(ctx, key, 0, "Pending")
		setReady(ctx, key, 1, "Running")
		// Somebody may have stopped it right before, freqtrade doesn't tell.
		poll(ctx, key, "stopped")
		Eventually(stateReconciled(ctx, key)).WithPolling(eventuallyPoll).
			Should(Equal(freqtradev1alpha1.ReasonBotNotRunning))
		Consistently(calls(ctx, key, "start")).WithTimeout(quiet).WithPolling(eventuallyPoll).Should(BeZero())
	})
})

// The remainder of this file covers the "never call an unreachable bot"
// skip path (P4-4) against the real envtest suite - see this file's own
// top comment for why that's the right layer for this specific case.
var _ = Describe("TradeBot state reconciliation (P4-4)", func() {
	It("sets StateReconciled=False/BotUnreachable when the bot has never been reachable", func() {
		ctx := context.Background()
		strategy := newTestStrategy("state-unreachable-strategy")
		Expect(k8sClient.Create(ctx, strategy)).To(Succeed())
		cfg := newTestTradeBotConfig("state-unreachable-config")
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		tradeBot := newTestTradeBot("state-unreachable-bot", strategy.Name, cfg.Name, "trade")
		Expect(k8sClient.Create(ctx, tradeBot)).To(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tradeBot.Name, Namespace: testNamespace}, tradeBot)).
				To(Succeed())
			cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
			g.Expect(cond).NotTo(BeNil(), "expected a StateReconciled condition")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(freqtradev1alpha1.ReasonBotUnreachable))
		}, "15s", "250ms").Should(Succeed())
	})

	// The mirror image: spec.state=Stopped doesn't change the outcome -
	// the bot being unreachable means the call is never even attempted,
	// regardless of what's desired.
	It("still reports BotUnreachable, never attempting a call, when spec.state=Stopped on an unreachable bot", func() {
		ctx := context.Background()
		strategy := newTestStrategy("state-unreachable-stopped-strategy")
		Expect(k8sClient.Create(ctx, strategy)).To(Succeed())
		cfg := newTestTradeBotConfig("state-unreachable-stopped-config")
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		tradeBot := newTestTradeBot("state-unreachable-stopped-bot", strategy.Name, cfg.Name, "trade")
		Expect(k8sClient.Create(ctx, tradeBot)).To(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tradeBot.Name, Namespace: testNamespace}, tradeBot)).
				To(Succeed())
			g.Expect(tradeBot.Finalizers).To(ContainElement(BotFinalizer))
		}).Should(Succeed())

		var beta freqtradev1beta1.TradeBot
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tradeBot.Name, Namespace: testNamespace}, &beta)).To(Succeed())
		beta.Spec.State = freqtradev1beta1.TradeBotStateStopped
		Expect(k8sClient.Update(ctx, &beta)).To(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tradeBot.Name, Namespace: testNamespace}, tradeBot)).
				To(Succeed())
			cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
			g.Expect(cond).NotTo(BeNil(), "expected a StateReconciled condition")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(freqtradev1alpha1.ReasonBotUnreachable))
		}, "15s", "250ms").Should(Succeed())
	})

	// Covers the Definition of Done's own acceptance criterion: "spec.state:
	// Stopped survives a pod restart - the operator re-stops the bot
	// unprompted." A pod restart is simulated the way it actually manifests
	// in status.bot.state: the poller (P4-3, which doesn't run in this
	// suite - see this file's own top comment) would observe the
	// freshly-restarted bot as "running" again, exactly like it was never
	// stopped. What matters here is that reconcileState *detects* that
	// mismatch and re-attempts the call on its own - there is no real bot
	// listening in envtest for the call to actually reach, so it fails
	// (StateChangeFailed, not StateChangePending), but that failure is
	// proof the reconciler tried: staying at BotUnreachable (the previous
	// It's outcome) would mean it never did.
	//
	// Status is set to reachable/running *before* spec.state changes,
	// deliberately: for a bot that should be Running, a status-only write
	// doesn't re-trigger Reconcile (controllers/tradebot/setup.go), so it
	// would otherwise sit unobserved until whatever the *previous* pass's own
	// RequeueAfter happens to fire, up to 15s later. Committing status first
	// means the spec.state write's own immediate, watch-triggered reconcile
	// already sees both at once. The specs above cover the other order.
	It("re-attempts the call when a reachable bot's observed state no longer matches spec.state", func() {
		ctx := context.Background()
		strategy := newTestStrategy("state-mismatch-strategy")
		Expect(k8sClient.Create(ctx, strategy)).To(Succeed())
		cfg := newTestTradeBotConfig("state-mismatch-config")
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		tradeBot := newTestTradeBot("state-mismatch-bot", strategy.Name, cfg.Name, "trade")
		Expect(k8sClient.Create(ctx, tradeBot)).To(Succeed())
		key := types.NamespacedName{Name: tradeBot.Name, Namespace: testNamespace}

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, tradeBot)).To(Succeed())
			g.Expect(tradeBot.Finalizers).To(ContainElement(BotFinalizer))
		}).Should(Succeed())

		// Simulate the poller having just observed a reachable, running bot
		// (as it would immediately after a restart) - retried as a whole
		// get-mutate-update sequence since the real reconciler is
		// concurrently patching this same object's status.
		Eventually(func(g Gomega) {
			var fresh freqtradev1alpha1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &fresh)).To(Succeed())
			meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
				Type: freqtradev1alpha1.ConditionBotReachable, Status: metav1.ConditionTrue,
				Reason: freqtradev1alpha1.ReasonAsExpected,
			})
			fresh.Status.Bot = &freqtradev1alpha1.BotStatus{State: "running"}
			g.Expect(k8sClient.Status().Update(ctx, &fresh)).To(Succeed())
		}).Should(Succeed())

		var beta freqtradev1beta1.TradeBot
		Expect(k8sClient.Get(ctx, key, &beta)).To(Succeed())
		beta.Spec.State = freqtradev1beta1.TradeBotStateStopped
		Expect(k8sClient.Update(ctx, &beta)).To(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, tradeBot)).To(Succeed())
			cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
			g.Expect(cond).NotTo(BeNil(), "expected a StateReconciled condition")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(freqtradev1alpha1.ReasonStateChangeFailed),
				"expected the reconciler to have attempted (and, with no real bot listening, failed) a call, "+
					"not stayed at BotUnreachable")
		}, "15s", "1s").Should(Succeed())
	})
})
