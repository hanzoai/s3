package s3api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api/s3err"
)

const readyzCheckTimeout = 2 * time.Second

func (s3a *S3ApiServer) StatusHandler(w http.ResponseWriter, r *http.Request) {
	// write out the response code and content type header
	s3err.WriteResponse(w, r, http.StatusOK, []byte{}, "")
}

// ReadyzHandler reports whether this S3 gateway is ready to serve traffic on
// both the HTTP (:9000) and Pure-PQ ZAP (:18902) listeners. It returns 503
// immediately once draining begins on SIGTERM/SIGINT or whenever upstream
// filer/master connectivity fails.
func (s3a *S3ApiServer) ReadyzHandler(w http.ResponseWriter, r *http.Request) {
	if s3a.IsDraining() {
		body, _ := json.Marshal(map[string]any{"ready": false, "draining": true})
		s3err.WriteResponse(w, r, http.StatusServiceUnavailable, body, "application/json")
		return
	}
	if err := s3a.checkReadiness(r.Context()); err != nil {
		body, _ := json.Marshal(map[string]any{"ready": false, "error": err.Error()})
		s3err.WriteResponse(w, r, http.StatusServiceUnavailable, body, "application/json")
		return
	}
	body, _ := json.Marshal(map[string]any{"ready": true})
	s3err.WriteResponse(w, r, http.StatusOK, body, "application/json")
}

func (s3a *S3ApiServer) checkReadiness(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, readyzCheckTimeout)
	defer cancel()

	if s3a.readyCheck != nil {
		return s3a.readyCheck(checkCtx)
	}
	if s3a.filerClient == nil && (s3a.option == nil || len(s3a.option.Filers) == 0) {
		return nil
	}
	return s3a.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		_, err := client.GetFilerConfiguration(checkCtx, &filer_pb.GetFilerConfigurationRequest{})
		return err
	})
}
