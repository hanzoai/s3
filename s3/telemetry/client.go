package telemetry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb"
	telemetrywire "hanzo.ai/s3/s3/wire/telemetry"
	"hanzo.ai/s3/telemetry/proto"
)

type Client struct {
	url        string
	enabled    bool
	instanceID string
	httpClient *http.Client
	dialOption pb.DialOption
	topologyId string
	sync.RWMutex
}

// NewClient creates a new telemetry client.
// When url uses a zap://, zap+pq://, or zap+purepq:// scheme, telemetry is
// delivered over fail-closed Pure-PQ mTLS 1.3 ZAP (MLKEM1024 + ML-DSA-65).
// HTTP/HTTPS URLs use JSON POST to /v1/collect for external collectors.
func NewClient(url string, enabled bool) *Client {
	return NewClientWithOption(url, enabled, pb.DialOption{})
}

// NewClientWithOption creates a telemetry client with an explicit Pure-PQ ZAP
// dial option (used for per-cluster TLS configs and tests).
func NewClientWithOption(url string, enabled bool, opt pb.DialOption) *Client {
	return &Client{
		url:        url,
		enabled:    enabled,
		instanceID: uuid.New().String(), // Generate UUID in memory only
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		dialOption: opt,
	}
}

func (c *Client) SetTopologyId(topologyId string) {
	c.Lock()
	defer c.Unlock()
	c.topologyId = topologyId
}

// IsEnabled returns whether telemetry is enabled
func (c *Client) IsEnabled() bool {
	return c.enabled && c.url != ""
}

// parseZAPEndpoint returns the host:port and true if raw uses a ZAP scheme
// (zap://, zap+pq://, or zap+purepq://). Port-less endpoints default to :9999.
func parseZAPEndpoint(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	low := strings.ToLower(trimmed)
	for _, pfx := range []string{"zap+purepq://", "zap+pq://", "zap://"} {
		if strings.HasPrefix(low, pfx) {
			addr := trimmed[len(pfx):]
			if i := strings.IndexByte(addr, '/'); i >= 0 {
				addr = addr[:i]
			}
			addr = strings.TrimSpace(addr)
			if addr != "" {
				if _, _, err := net.SplitHostPort(addr); err != nil {
					addr = net.JoinHostPort(strings.Trim(addr, "[]"), "9999")
				}
			}
			return addr, true
		}
	}
	return "", false
}

// SendTelemetry sends telemetry data synchronously. ZAP URLs ride fail-closed
// Pure-PQ mTLS 1.3 ZAP; HTTP/HTTPS URLs use JSON POST.
func (c *Client) SendTelemetry(data *proto.TelemetryData) error {
	if !c.IsEnabled() || data == nil {
		return nil
	}

	// Work on a copy to avoid mutating the caller's TelemetryData
	cp := *data
	clonedData := &cp

	// Set the topology ID
	c.RLock()
	if c.topologyId != "" {
		clonedData.TopologyId = c.topologyId
	}
	c.RUnlock()

	if addr, isZAP := parseZAPEndpoint(c.url); isZAP {
		return c.sendZAP(addr, clonedData)
	}
	return c.sendJSON(clonedData)
}

// SendTelemetryAsync sends telemetry data asynchronously
func (c *Client) SendTelemetryAsync(data *proto.TelemetryData) {
	if !c.IsEnabled() {
		return
	}

	go func() {
		if err := c.SendTelemetry(data); err != nil {
			glog.V(1).Infof("Failed to send telemetry: %v", err)
		}
	}()
}

// sendZAP delivers telemetry over fail-closed Pure-PQ mTLS 1.3 ZAP.
func (c *Client) sendZAP(addr string, data *proto.TelemetryData) error {
	conn, err := pb.DialZapWithOption(addr, "grpc.master", c.dialOption)
	if err != nil {
		return fmt.Errorf("failed to dial Pure-PQ ZAP telemetry server %s: %w", addr, err)
	}
	cli := telemetrywire.NewClient(conn)
	defer cli.Close()

	resp, err := cli.Collect(telemetrywire.CollectRequestInput{
		TopologyId:        data.TopologyId,
		Version:           data.Version,
		Os:                data.Os,
		VolumeServerCount: data.VolumeServerCount,
		TotalDiskBytes:    data.TotalDiskBytes,
		TotalVolumeCount:  data.TotalVolumeCount,
		FilerCount:        data.FilerCount,
		BrokerCount:       data.BrokerCount,
		Timestamp:         data.Timestamp,
	})
	if err != nil {
		return fmt.Errorf("failed to send telemetry via ZAP: %w", err)
	}
	if !resp.Success {
		return fmt.Errorf("telemetry ZAP server rejected payload: %s", resp.Message)
	}
	glog.V(2).Infof("Telemetry sent successfully via Pure-PQ ZAP")
	return nil
}

// sendJSON sends data using JSON format.
func (c *Client) sendJSON(data *proto.TelemetryData) error {
	req := &proto.TelemetryRequest{
		Data: data,
	}

	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("failed to marshal telemetry json: %w", err)
	}

	httpReq, err := http.NewRequest("POST", c.url, bytes.NewBuffer(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", fmt.Sprintf("Hanzo/%s", data.Version))

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server returned status %d", resp.StatusCode)
	}

	glog.V(2).Infof("Telemetry sent successfully via JSON")
	return nil
}

// GetInstanceID returns the current instance ID
func (c *Client) GetInstanceID() string {
	return c.instanceID
}
