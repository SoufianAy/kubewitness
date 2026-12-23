package tools_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
	"github.com/SoufianAy/kubewitness/internal/traces"
)

func TestInvestigateEventOrder(t *testing.T) {
	warning := func(name string, ago time.Duration) corev1.Event {
		return corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: "app-shop"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "web-1"},
			Type:           corev1.EventTypeWarning, Reason: "BackOff", Message: name,
			EventTime: metav1.NewMicroTime(now.Add(-ago)),
		}
	}
	events := []corev1.Event{warning("expired", 2*time.Hour), warning("later", time.Minute), warning("b", time.Hour), warning("a", time.Hour), warning("future", -time.Minute)}
	for _, order := range [][]int{{0, 1, 2, 3, 4}, {4, 3, 2, 1, 0}, {1, 0, 3, 4, 2}} {
		clients := newTestClients(t, nil)
		clients.Typed.(*fake.Clientset).PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
			list := &corev1.EventList{}
			for _, i := range order {
				list.Items = append(list.Items, events[i])
			}
			return true, list, nil
		})
		cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
		out, failed := call(t, cs, "investigate", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop"})
		if failed || strings.Count(out, "event   BackOff") != 1 {
			t.Fatal(out)
		}
		mustContain(t, out, "T11:00:00Z event   BackOff Pod/web-1: a (x1; Event a)")
	}
}

type unavailableSpans struct {
	traces.Backend
	err error
}

func (b unavailableSpans) Trace(context.Context, string) ([]*traces.Span, error) { return nil, b.err }

func TestInvestigateTraceGaps(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("timeout token=abcdef01234567"), "trace details: timeout"},
		{nil, "trace details: no spans returned"},
	} {
		tempo, _ := fakeTempo(t)
		cs := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Policy: policy.Default(), Now: nowFunc, Traces: unavailableSpans{tempo, tc.err}})
		out, failed := call(t, cs, "investigate", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop"})
		if failed || strings.Contains(out, "abcdef01234567") {
			t.Fatal(out)
		}
		mustContain(t, out, "2 failing traces", "Not checked:", tc.want)
	}
}

func TestInvestigatePodSnapshot(t *testing.T) {
	clients := newTestClients(t, nil)
	prom, _ := fakePrometheus(t)
	loki, _ := fakeLoki(t)
	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc, Metrics: prom, Logs: loki})
	out, failed := call(t, cs, "investigate", map[string]any{"kind": "deploy", "name": "web", "namespace": "app-shop", "since": "1m"})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "Loki, 2 lines read", "payment failed")
	lists := 0
	for _, a := range clients.Typed.(*fake.Clientset).Actions() {
		if a.Matches("list", "pods") {
			lists++
		}
	}
	if lists != 1 {
		t.Fatalf("got %d pod lists, want one", lists)
	}
}
