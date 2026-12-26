package proto

// TelemetryData represents cluster-level telemetry information.
type TelemetryData struct {
	TopologyId        string `json:"topology_id,omitempty"`
	Version           string `json:"version,omitempty"`
	Os                string `json:"os,omitempty"`
	VolumeServerCount int32  `json:"volume_server_count,omitempty"`
	TotalDiskBytes    uint64 `json:"total_disk_bytes,omitempty"`
	TotalVolumeCount  int32  `json:"total_volume_count,omitempty"`
	FilerCount        int32  `json:"filer_count,omitempty"`
	BrokerCount       int32  `json:"broker_count,omitempty"`
	Timestamp         int64  `json:"timestamp,omitempty"`
}

// TelemetryRequest is sent from Hanzo clusters to the telemetry server.
type TelemetryRequest struct {
	Data *TelemetryData `json:"data,omitempty"`
}

// TelemetryResponse is returned by the telemetry server.
type TelemetryResponse struct {
	Success bool   `json:"success,omitempty"`
	Message string `json:"message,omitempty"`
}
