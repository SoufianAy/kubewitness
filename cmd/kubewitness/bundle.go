package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

const (
	bundleFormat   = "kubewitness.io/support-bundle/v1"
	maxBundleBytes = 512 << 10
	bundleTimeout  = 2 * time.Minute
)

type bundleTarget struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Since     string `json:"since"`
}

type supportBundle struct {
	Format string       `json:"format"`
	Target bundleTarget `json:"target"`
	Start  time.Time    `json:"windowStart"`
	End    time.Time    `json:"windowEnd"`
	Report string       `json:"report"`
}

func (target bundleTarget) validate() (time.Duration, error) {
	if len(target.Kind) > 40 || len(validation.IsDNS1123Subdomain(strings.ToLower(target.Kind))) > 0 ||
		len(validation.IsDNS1123Label(target.Namespace)) > 0 || len(validation.IsDNS1123Subdomain(target.Name)) > 0 {
		return 0, errors.New("invalid bundle kind, namespace or workload name")
	}
	window, err := time.ParseDuration(target.Since)
	if err != nil || window < time.Minute || window > 7*24*time.Hour {
		return 0, errors.New("bundle window must be between 1m and 168h")
	}
	return window, nil
}

func runBundle(args []string) error {
	switch {
	case len(args) == 1 && args[0] == "inspect":
		return inspectBundle(os.Stdin, os.Stdout)
	case len(args) >= 5 && args[0] == "collect":
		input := bundleTarget{Kind: args[1], Namespace: args[2], Name: args[3], Since: args[4]}
		if _, err := input.validate(); err != nil {
			return err
		}
		return runServer(args[5:], &input)
	default:
		return errors.New("usage: kubewitness bundle collect KIND NAMESPACE NAME WINDOW [configuration flags] or kubewitness bundle inspect < FILE")
	}
}

// collectBundle uses the normal MCP tool so audit, scope, tool selection and
// backend budgets also apply to this local entry point.
func collectBundle(ctx context.Context, srv *mcp.Server, target bundleTarget, end time.Time, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, bundleTimeout)
	defer cancel()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		return err
	}
	defer func() { _ = serverSession.Close() }()
	clientSession, err := mcp.NewClient(&mcp.Implementation{Name: "kubewitness bundle"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		return err
	}
	defer func() { _ = clientSession.Close() }()
	result, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "investigate", Arguments: map[string]string{
			"kind": target.Kind, "namespace": target.Namespace, "name": target.Name, "since": target.Since,
		},
	})
	if err != nil {
		return err
	}
	report, ok := firstText(result)
	if !ok {
		return errors.New("investigate returned no text report")
	}
	if result.IsError {
		return fmt.Errorf("investigation failed: %s", redact.Text(report))
	}
	window, err := target.validate()
	if err != nil {
		return err
	}
	bundle := supportBundle{
		Format: bundleFormat, Target: target, Start: end.Add(-window), End: end,
		Report: safeBundleText(report),
	}
	data, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return err
	}
	if len(data)+1 > maxBundleBytes {
		return errors.New("support bundle exceeds the file size limit")
	}
	_, err = out.Write(append(data, '\n'))
	return err
}

func firstText(result *mcp.CallToolResult) (string, bool) {
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			return text.Text, true
		}
	}
	return "", false
}

func safeBundleText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, redact.Text(s))
}

func inspectBundle(in io.Reader, out io.Writer) error {
	data, err := io.ReadAll(io.LimitReader(in, maxBundleBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxBundleBytes {
		return errors.New("support bundle exceeds the file size limit")
	}
	var bundle supportBundle
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bundle); err != nil {
		// Decoder errors may contain arbitrary text from an untrusted file.
		return errors.New("cannot decode support bundle: check JSON fields and timestamps")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the support bundle")
	}
	report := safeBundleText(bundle.Report)
	if bundle.Format != bundleFormat || strings.TrimSpace(report) == "" || bundle.Start.IsZero() || bundle.End.IsZero() {
		return errors.New("unsupported or incomplete support bundle")
	}
	window, err := bundle.Target.validate()
	if err != nil {
		return err
	}
	if bundle.End.Sub(bundle.Start) != window {
		return errors.New("bundle timestamps do not match the requested window")
	}
	_, err = fmt.Fprintf(out, "Saved investigation for %s %s/%s\nWindow: %s to %s\n\n%s\n",
		safeBundleText(bundle.Target.Kind), safeBundleText(bundle.Target.Namespace), safeBundleText(bundle.Target.Name),
		bundle.Start.Format(time.RFC3339), bundle.End.Format(time.RFC3339), report)
	return err
}
