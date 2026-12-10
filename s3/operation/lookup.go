package operation

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"hanzo.ai/s3/s3/pb"

	"hanzo.ai/s3/s3/pb/master_pb"
)

type Location struct {
	Url        string `json:"url,omitempty"`
	PublicUrl  string `json:"publicUrl,omitempty"`
	DataCenter string `json:"dataCenter,omitempty"`
	GrpcPort   int    `json:"grpcPort,omitempty"`
}

func (l *Location) ServerAddress() pb.ServerAddress {
	return pb.NewServerAddressWithGrpcPort(l.Url, l.GrpcPort)
}

type LookupResult struct {
	VolumeOrFileId string     `json:"volumeOrFileId,omitempty"`
	Locations      []Location `json:"locations,omitempty"`
	Jwt            string     `json:"jwt,omitempty"`
	Error          string     `json:"error,omitempty"`
	NotFound       bool       `json:"-"`
}

func (lr *LookupResult) String() string {
	return fmt.Sprintf("VolumeOrFileId:%s, Locations:%v, Error:%s", lr.VolumeOrFileId, lr.Locations, lr.Error)
}

var (
	vc VidCache // caching of volume locations, re-check if after 10 minutes
)

func LookupFileId(masterFn GetMasterFn, grpcDialOption pb.DialOption, fileId string) (fullUrl string, jwt string, err error) {
	parts := strings.Split(fileId, ",")
	if len(parts) != 2 {
		return "", jwt, errors.New("Invalid fileId " + fileId)
	}
	lookup, lookupError := LookupVolumeId(masterFn, grpcDialOption, parts[0])
	if lookupError != nil {
		return "", jwt, lookupError
	}
	if len(lookup.Locations) == 0 {
		return "", jwt, errors.New("File Not Found")
	}
	return "http://" + lookup.Locations[rand.IntN(len(lookup.Locations))].Url + "/" + fileId, lookup.Jwt, nil
}

const defaultLookupVolumeTimeout = 10 * time.Second

func LookupVolumeId(masterFn GetMasterFn, grpcDialOption pb.DialOption, vid string) (*LookupResult, error) {
	return LookupVolumeIdCtx(context.Background(), masterFn, grpcDialOption, vid)
}

// LookupVolumeIdCtx looks up a single volume ID while respecting caller
// context deadlines and cancellation.
func LookupVolumeIdCtx(ctx context.Context, masterFn GetMasterFn, grpcDialOption pb.DialOption, vid string) (*LookupResult, error) {
	results, err := LookupVolumeIdsCtx(ctx, masterFn, grpcDialOption, []string{vid})
	if err != nil {
		return nil, err
	}
	return results[vid], nil
}

// LookupVolumeIds find volume locations by cache and actual lookup
func LookupVolumeIds(masterFn GetMasterFn, grpcDialOption pb.DialOption, vids []string) (map[string]*LookupResult, error) {
	return LookupVolumeIdsCtx(context.Background(), masterFn, grpcDialOption, vids)
}

// LookupVolumeIdsCtx finds volume locations by cache and master lookup while
// enforcing caller cancellation and a bounded per-RPC timeout.
func LookupVolumeIdsCtx(ctx context.Context, masterFn GetMasterFn, grpcDialOption pb.DialOption, vids []string) (map[string]*LookupResult, error) {
	ret := make(map[string]*LookupResult)
	var unknown_vids []string

	//check vid cache first
	for _, vid := range vids {
		locations, cacheErr := vc.Get(vid)
		if cacheErr == nil {
			ret[vid] = &LookupResult{VolumeOrFileId: vid, Locations: locations}
		} else {
			unknown_vids = append(unknown_vids, vid)
		}
	}
	//return success if all volume ids are known
	if len(unknown_vids) == 0 {
		return ret, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	lookupCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		lookupCtx, cancel = context.WithTimeout(ctx, defaultLookupVolumeTimeout)
		defer cancel()
	}

	//only query unknown_vids
	err := WithMasterServerClient(lookupCtx, false, masterFn(lookupCtx), grpcDialOption, func(masterClient master_pb.HanzoClient) error {

		req := &master_pb.LookupVolumeRequest{
			VolumeOrFileIds: unknown_vids,
		}
		resp, grpcErr := masterClient.LookupVolume(lookupCtx, req)
		if grpcErr != nil {
			return grpcErr
		}

		//set newly checked vids to cache
		for _, vidLocations := range resp.VolumeIdLocations {
			var locations []Location
			for _, loc := range vidLocations.Locations {
				locations = append(locations, Location{
					Url:        loc.Url,
					PublicUrl:  loc.PublicUrl,
					DataCenter: loc.DataCenter,
					GrpcPort:   int(loc.GrpcPort),
				})
			}
			if vidLocations.Error == "" {
				vc.Set(vidLocations.VolumeOrFileId, locations, 10*time.Minute)
			}
			ret[vidLocations.VolumeOrFileId] = &LookupResult{
				VolumeOrFileId: vidLocations.VolumeOrFileId,
				Locations:      locations,
				Jwt:            vidLocations.Auth,
				Error:          vidLocations.Error,
			}
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	return ret, nil
}
