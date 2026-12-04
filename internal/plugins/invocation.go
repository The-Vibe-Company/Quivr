package plugins

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

// ErrUnavailable means the pinned plugin could not serve an invocation.
var ErrUnavailable error = unavailable{}

type unavailable struct{}

func (unavailable) Error() string      { return "plugin_unavailable" }
func (unavailable) PluginUnavailable() {}

// ErrCallDeadline distinguishes a plugin invocation deadline from an outage.
var ErrCallDeadline = errors.New("plugin call reached its deadline")

// PluginError is a valid error envelope declared by the plugin.
type PluginError struct {
	Status        int
	Code, Message string
	Retryable     bool
	HasRetryAfter bool
}

func (e *PluginError) Error() string {
	return fmt.Sprintf("plugin error %s (HTTP %d, retryable=%t): %s", e.Code, e.Status, e.Retryable, e.Message)
}

// CongestionCause uses checked status and envelope fields. The SDK sends
// generic retryable errors as HTTP 503, so a 503 envelope alone is ambiguous.
func (e *PluginError) CongestionCause() workqueue.Congestion {
	if !e.Retryable {
		return ""
	}
	switch {
	case e.Status == http.StatusTooManyRequests || e.Status == http.StatusServiceUnavailable && e.HasRetryAfter:
		return workqueue.ProviderThrottled
	case e.Status == http.StatusServiceUnavailable && e.Code == "provider_throttled":
		return workqueue.ProviderThrottled
	case e.Status == http.StatusServiceUnavailable && e.Code == "provider_timeout":
		return workqueue.DependencyTimeout
	case e.Status == http.StatusServiceUnavailable && e.Code == "provider_unavailable":
		return workqueue.DependencyUnavailable
	default:
		return ""
	}
}

// InvalidOutput is an answer the engine refuses under the plugin contract.
type InvalidOutput struct{ Issues []Issue }

func (e *InvalidOutput) Error() string {
	return "invalid normalizer output: " + DescribeIssues(e.Issues)
}

// DescribeIssues formats contract violations as a bounded diagnostic.
func DescribeIssues(issues []Issue) string {
	parts := make([]string, 0, len(issues))
	for _, i := range issues {
		parts = append(parts, strings.TrimSpace(i.Code+" "+i.Path+": "+i.Message))
	}
	return BoundedDiagnostic(strings.Join(parts, "; "), 1000)
}

// BoundedDiagnostic preserves valid text and marks truncation within the bound.
func BoundedDiagnostic(s string, limit int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\x00", "")
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	const suffix = "… [truncated]"
	marker := []rune(suffix)
	if limit <= len(marker) {
		return string(marker[:max(0, limit)])
	}
	return string(r[:limit-len(marker)]) + suffix
}

// NormalizerWarning is a warning from a checked normalizer response.
type NormalizerWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// NormalizerResponse contains a checked normalizer output.
type NormalizerResponse struct {
	Manifest   content.Manifest    `json:"manifest"`
	Extensions content.Extensions  `json:"extensions,omitempty"`
	Language   string              `json:"language,omitempty"`
	Warnings   []NormalizerWarning `json:"warnings,omitempty"`
	// PartMedia and Derivatives (Plugin API 0.22.0, normalizer_derivatives)
	// describe the Manifest's Blob Parts and carry bounded renditions of them,
	// which only the engine stores.
	PartMedia   []content.BlobPartFacts `json:"part_media,omitempty"`
	Derivatives []NormalizerDerivative  `json:"derivatives,omitempty"`
}

// NormalizerDerivative is one bounded rendition of a Blob Part a normalizer
// returns inline; Data is base64 on the wire.
type NormalizerDerivative struct {
	PartKey   string `json:"part_key"`
	Kind      string `json:"kind"`
	Variant   string `json:"variant"`
	MediaType string `json:"media_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	SHA256    string `json:"sha256"`
	Data      []byte `json:"data"`
}

// InvocationID identifies one attempt, while a request's key identifies work.
func InvocationID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "inv_" + hex.EncodeToString(b[:])
}
