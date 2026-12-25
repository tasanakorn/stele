package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// telemetryTimeout caps the telemetry POST well below the client's default
// 10s so a slow or down server can never stall a statusline render.
const telemetryTimeout = 500 * time.Millisecond

// TelemetryRequest is the body of `steop.telemetry` (PRD-028). The quota/cost/
// context sub-objects are forwarded verbatim from the statusline payload as
// `any`, so the wire shape mirrors Claude Code's schema with no re-modelling
// (the server only routes the blob, it never reads inside them).
type TelemetryRequest struct {
	SessionID     string `json:"session_id"`
	Host          string `json:"host,omitempty"`
	ProjectDir    string `json:"project_dir,omitempty"`
	Model         string `json:"model,omitempty"`
	Phase         string `json:"phase,omitempty"`
	Mode          string `json:"mode,omitempty"`
	ContextWindow any    `json:"context_window,omitempty"`
	Cost          any    `json:"cost,omitempty"`
	RateLimits    any    `json:"rate_limits,omitempty"`
}

// Telemetry publishes a session telemetry snapshot to the mesh via
// stele-server (which puts it on zenoh on the client's behalf). Best-effort:
// the caller is expected to swallow any returned error. Uses a tight,
// dedicated timeout rather than the shared client timeout.
func (c *Client) Telemetry(req TelemetryRequest) error {
	buf, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal telemetry: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), telemetryTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(
		ctx, "POST", c.baseURL+"/api/v1/steop/steop.telemetry", bytes.NewReader(buf),
	)
	if err != nil {
		return fmt.Errorf("new telemetry request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.authKey != "" {
		httpReq.Header.Set("X-Stele-Key", c.authKey)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("telemetry: status %d", resp.StatusCode)
	}
	return nil
}
