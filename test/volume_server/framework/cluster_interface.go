package framework

import (
	"testing"

	"hanzo.ai/s3/test/volume_server/matrix"
)

// TestCluster is the common interface for single-volume cluster harnesses.
type TestCluster interface {
	MasterAddress() string
	VolumeAdminAddress() string
	VolumePublicAddress() string
	VolumeGRPCAddress() string
	VolumeServerAddress() string
	MasterURL() string
	VolumeAdminURL() string
	VolumePublicURL() string
	BaseDir() string
	Stop()
}

// StartVolumeCluster starts a single-volume cluster using the Go volume server.
func StartVolumeCluster(t testing.TB, profile matrix.Profile) TestCluster {
	t.Helper()
	return StartSingleVolumeCluster(t, profile)
}

// MultiCluster is the common interface for multi-volume cluster harnesses.
type MultiCluster interface {
	MasterAddress() string
	MasterURL() string
	BaseDir() string
	VolumeAdminAddress(index int) string
	VolumeAdminURL(index int) string
	VolumePublicAddress(index int) string
	VolumePublicURL(index int) string
	VolumeGRPCAddress(index int) string
	Stop()
}

// StartMultiVolumeClusterAuto starts a multi-volume cluster using Go volume servers.
func StartMultiVolumeClusterAuto(t testing.TB, profile matrix.Profile, count int) MultiCluster {
	t.Helper()
	return StartMultiVolumeCluster(t, profile, count)
}
