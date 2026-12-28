package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

type listEventsIn struct {
	Namespace    string `json:"namespace,omitempty" jsonschema:"namespace; empty means all namespaces (refused when kubewitness is scoped)"`
	Kind         string `json:"kind,omitempty" jsonschema:"only events about objects of this kind, e.g. Pod, Deployment, Node"`
	Name         string `json:"name,omitempty" jsonschema:"only events about the object with this name"`
	WarningsOnly bool   `json:"warningsOnly,omitempty" jsonschema:"only Warning events"`
	Limit        int64  `json:"limit,omitempty" jsonschema:"maximum number of events, newest first; default 50, max 500"`
}

type getPodLogsIn struct {
	Namespace    string `json:"namespace" jsonschema:"namespace of the pod"`
	Name         string `json:"name" jsonschema:"pod name"`
	Container    string `json:"container,omitempty" jsonschema:"container name; required when the pod has more than one container"`
	TailLines    int64  `json:"tailLines,omitempty" jsonschema:"number of lines from the end; default 200"`
	SinceSeconds int64  `json:"sinceSeconds,omitempty" jsonschema:"only lines newer than this many seconds"`
	Previous     bool   `json:"previous,omitempty" jsonschema:"logs of the previous container instance, useful when a restarted container is running again"`
}

func registerListEvents(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "list_events",
		Description: "List Kubernetes events, newest first, optionally only for one object or only warnings. " +
			"Events explain most scheduling, image pull, probe and volume problems. They expire after about an hour by default.",
		Annotations: readOnly("List events"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listEventsIn) (*mcp.CallToolResult, any, error) {
		if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
		sel := fields.Set{}
		if in.Kind != "" {
			sel["involvedObject.kind"] = in.Kind
		}
		if in.Name != "" {
			sel["involvedObject.name"] = in.Name
		}
		if in.WarningsOnly {
			sel["type"] = corev1.EventTypeWarning
		}
		list, err := d.Clients.Typed.CoreV1().Events(in.Namespace).List(ctx, metav1.ListOptions{
			FieldSelector: sel.AsSelector().String(),
		})
		if err != nil {
			return nil, nil, explain(err)
		}

		// Filter again locally: not every API server or fake honours every field selector.
		events := make([]corev1.Event, 0, len(list.Items))
		for _, e := range list.Items {
			if (in.Kind == "" || strings.EqualFold(e.InvolvedObject.Kind, in.Kind)) &&
				(in.Name == "" || e.InvolvedObject.Name == in.Name) &&
				(!in.WarningsOnly || e.Type == corev1.EventTypeWarning) {
				events = append(events, e)
			}
		}
		sort.Slice(events, func(i, j int) bool { return lastSeen(events[i]).After(lastSeen(events[j])) })
		limit := clamp(in.Limit, 50, 500)
		total := len(events)
		if int64(total) > limit {
			events = events[:limit]
		}

		if len(events) == 0 {
			return d.text("No matching events. Events expire after about an hour; check the object's status and logs instead.\n"), nil, nil
		}
		var b strings.Builder
		now := d.now()
		for _, e := range events {
			count := ""
			if e.Count > 1 {
				count = fmt.Sprintf(" (x%d)", e.Count)
			}
			ns := ""
			if in.Namespace == "" {
				ns = e.InvolvedObject.Namespace + "/"
			}
			fmt.Fprintf(&b, "%s ago\t%s\t%s\t%s%s/%s: %s%s\n",
				age(now.Sub(lastSeen(e))), e.Type, e.Reason, ns, e.InvolvedObject.Kind, e.InvolvedObject.Name,
				strings.TrimSpace(redact.Text(e.Message)), count)
		}
		if total > len(events) {
			fmt.Fprintf(&b, "[%d older events not shown]\n", total-len(events))
		}
		return d.text(b.String()), nil, nil
	})
}

func lastSeen(e corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case e.Series != nil && !e.Series.LastObservedTime.IsZero():
		return e.Series.LastObservedTime.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	default:
		return e.CreationTimestamp.Time
	}
}

func registerGetPodLogs(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "get_pod_logs",
		Description: "Get the last lines of a container's logs. For a crash-looping container the current, terminated instance " +
			"usually shows the crash; set previous=true when the container restarted and is running again. Credentials in log lines are redacted.",
		Annotations: readOnly("Get pod logs"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getPodLogsIn) (*mcp.CallToolResult, any, error) {
		if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
		opts := &corev1.PodLogOptions{
			Container: in.Container,
			Previous:  in.Previous,
		}
		tail := clamp(in.TailLines, 200, d.Policy.MaxLogLines)
		opts.TailLines = &tail
		if in.SinceSeconds > 0 {
			opts.SinceSeconds = &in.SinceSeconds
		}

		raw, err := d.Clients.Typed.CoreV1().Pods(in.Namespace).GetLogs(in.Name, opts).DoRaw(ctx)
		if err != nil {
			return nil, nil, explain(err)
		}
		if bytes.HasPrefix(raw, []byte("unable to retrieve container logs")) {
			// The kubelet answers 200 with this text when the log file of the
			// requested instance is gone (garbage-collected crash-loop runs).
			hint := "the node no longer has logs for this container instance"
			if in.Previous {
				hint += "; try previous=false: in a crash loop the current, terminated instance holds the last crash"
			}
			return nil, nil, errors.New(hint)
		}
		logs := redact.Text(string(raw))
		if strings.TrimSpace(logs) == "" {
			return d.text("(no log output in the selected window)\n"), nil, nil
		}
		return d.text(logs), nil, nil
	})
}

func newerEvent(a, b *corev1.Event) bool {
	ta, tb := lastSeen(*a), lastSeen(*b)
	return ta.After(tb) || (ta.Equal(tb) && a.Name < b.Name)
}
