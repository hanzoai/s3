package master

import "testing"

func TestStreamToWireNilSafe(t *testing.T) {
	if got := KeepConnectedRespToWire(nil); got != nil {
		t.Fatalf("KeepConnectedRespToWire(nil) = %v, want nil", got)
	}
	if got := KeepConnectedReqToWire(nil); got != nil {
		t.Fatalf("KeepConnectedReqToWire(nil) = %v, want nil", got)
	}
	if got := HeartbeatRespToWire(nil); got != nil {
		t.Fatalf("HeartbeatRespToWire(nil) = %v, want nil", got)
	}
	if got := HeartbeatReqToWire(nil); got != nil {
		t.Fatalf("HeartbeatReqToWire(nil) = %v, want nil", got)
	}
	if got := AssignRespToWire(nil); got != nil {
		t.Fatalf("AssignRespToWire(nil) = %v, want nil", got)
	}
	if got := LookupVolumeRespToWire(nil); got != nil {
		t.Fatalf("LookupVolumeRespToWire(nil) = %v, want nil", got)
	}
}
