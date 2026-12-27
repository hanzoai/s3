// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package operation

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"hanzo.ai/s3/s3/security"
)

// LocalVolumeHandler allows in-process callers (colocated S3 gateway/filer in
// `s3 server` or `s3 mini`) to read and write single-replica local volume
// needles directly against the real disk Volume Store without loopback HTTP
// multipart encoding/decoding. Returning handled=false falls back to the
// standard HTTP volume path transparently.
type LocalVolumeHandler interface {
	WriteLocalChunk(ctx context.Context, fid string, data []byte, mimeType string, contentMd5 string, jwt security.EncodedJwt) (res *UploadResult, handled bool, err error)
	ReadLocalChunk(ctx context.Context, fid string, offset, size int64) (data []byte, handled bool, err error)
}

type localVolumeEntry struct {
	hosts   map[string]struct{}
	handler LocalVolumeHandler
}

var (
	localVolumeMu    sync.RWMutex
	localVolumes     = make(map[int]*localVolumeEntry)
	localVolumeCount atomic.Int32
)

// RegisterLocalVolume registers an in-process LocalVolumeHandler for port.
func RegisterLocalVolume(port int, h LocalVolumeHandler, hosts ...string) {
	if port <= 0 || h == nil {
		return
	}
	set := map[string]struct{}{
		"":          {},
		"localhost": {},
		"127.0.0.1": {},
		"::1":       {},
	}
	for _, host := range hosts {
		if host != "" && host != "0.0.0.0" && host != "::" {
			set[host] = struct{}{}
		}
	}
	localVolumeMu.Lock()
	localVolumes[port] = &localVolumeEntry{hosts: set, handler: h}
	localVolumeCount.Store(int32(len(localVolumes)))
	localVolumeMu.Unlock()
}

// UnregisterLocalVolume removes the in-process volume handler for port.
func UnregisterLocalVolume(port int) {
	localVolumeMu.Lock()
	delete(localVolumes, port)
	localVolumeCount.Store(int32(len(localVolumes)))
	localVolumeMu.Unlock()
}

// LookupLocalVolume returns the in-process LocalVolumeHandler matching hostPort
// (e.g. "127.0.0.1:8080" or "http://127.0.0.1:8080"), or nil if remote.
func LookupLocalVolume(hostPort string) LocalVolumeHandler {
	if localVolumeCount.Load() == 0 {
		return nil
	}
	addr := strings.TrimPrefix(strings.TrimPrefix(hostPort, "http://"), "https://")
	if idx := strings.IndexByte(addr, '/'); idx >= 0 {
		addr = addr[:idx]
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil
	}
	localVolumeMu.RLock()
	entry := localVolumes[port]
	if entry != nil {
		if _, ok := entry.hosts[host]; ok {
			h := entry.handler
			localVolumeMu.RUnlock()
			return h
		}
	}
	localVolumeMu.RUnlock()
	return nil
}
