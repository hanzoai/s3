package util

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"hanzo.ai/s3/s3/glog"
)

// MinFreeSpaceType is the type of MinFreeSpace.
type MinFreeSpaceType int

const (
	// AsPercent set the MinFreeSpaceType to a percentage value from 0 to 100.
	AsPercent MinFreeSpaceType = iota
	// AsBytes set the MinFreeSpaceType to a absolute value bytes.
	AsBytes
)

// MinFreeSpace is type that defines the limit for the minimum free space.
type MinFreeSpace struct {
	Type    MinFreeSpaceType
	Bytes   uint64
	Percent float32
	Raw     string
}

// IsLow tells whether the free space is low or not.
func (s MinFreeSpace) IsLow(freeBytes uint64, freePercent float32) (yes bool, desc string) {
	return s.IsLowWithHysteresis(freeBytes, freePercent, false)
}

// IsLowWithHysteresis adds a recovery margin (2% for percentage thresholds,
// 5% for byte thresholds) when the disk is already marked low so volumes
// hovering near the threshold do not flap rapidly between writable and read-only.
func (s MinFreeSpace) IsLowWithHysteresis(freeBytes uint64, freePercent float32, currentlyLow bool) (yes bool, desc string) {
	switch s.Type {
	case AsPercent:
		threshold := s.Percent
		if currentlyLow {
			threshold = min(float32(100), s.Percent+2.0)
		}
		yes = freePercent < threshold
		op := IfElse(yes, "<", ">=")
		return yes, fmt.Sprintf("disk free %.2f%% %s required %.2f%%", freePercent, op, threshold)
	case AsBytes:
		threshold := s.Bytes
		if currentlyLow {
			threshold = s.Bytes + s.Bytes/20
			if threshold < s.Bytes {
				threshold = s.Bytes
			}
		}
		yes = freeBytes < threshold
		op := IfElse(yes, "<", ">=")
		return yes, fmt.Sprintf("disk free %s %s required %s",
			BytesToHumanReadable(freeBytes), op, BytesToHumanReadable(threshold))
	}

	return false, ""
}

func (s MinFreeSpace) AvailableSpace(freeBytes uint64, totalBytes uint64) uint64 {
	var minFreeSpaceBytes uint64
	switch s.Type {
	case AsPercent:
		minFreeSpaceBytes = uint64((float32(totalBytes) * s.Percent) / 100)
	case AsBytes:
		minFreeSpaceBytes = s.Bytes
	}
	if minFreeSpaceBytes > freeBytes {
		return 0
	}
	return freeBytes - minFreeSpaceBytes
}

// String returns a string representation of MinFreeSpace.
func (s MinFreeSpace) String() string {
	switch s.Type {
	case AsPercent:
		return fmt.Sprintf("%.2f%%", s.Percent)
	default:
		return s.Raw
	}
}

// MustParseMinFreeSpace parses comma-separated argument for min free space setting.
// minFreeSpace has the high priority than minFreeSpacePercent if it is set.
func MustParseMinFreeSpace(minFreeSpace string, minFreeSpacePercent string) (spaces []MinFreeSpace) {
	ss := strings.Split(EmptyTo(minFreeSpace, minFreeSpacePercent), ",")
	for _, freeString := range ss {
		if vv, e := ParseMinFreeSpace(freeString); e == nil {
			spaces = append(spaces, *vv)
		} else {
			glog.Fatalf("The value specified in -minFreeSpace not a valid value %s", freeString)
		}
	}

	return spaces
}

var ErrMinFreeSpaceBadValue = errors.New("minFreeSpace is invalid")

// ParseMinFreeSpace parses min free space expression s as percentage like 1, 10, 15%
// or human readable size like 10G, 120GiB.
func ParseMinFreeSpace(s string) (*MinFreeSpace, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, ErrMinFreeSpaceBadValue
	}
	if strings.HasSuffix(trimmed, "%") {
		num := strings.TrimSpace(strings.TrimSuffix(trimmed, "%"))
		percent, err := strconv.ParseFloat(num, 32)
		if err != nil || percent < 0 || percent > 100 {
			return nil, ErrMinFreeSpaceBadValue
		}
		return &MinFreeSpace{Type: AsPercent, Percent: float32(percent), Raw: trimmed}, nil
	}

	if percent, e := strconv.ParseFloat(trimmed, 32); e == nil {
		if percent < 0 || percent > 100 {
			return nil, ErrMinFreeSpaceBadValue
		}
		return &MinFreeSpace{Type: AsPercent, Percent: float32(percent), Raw: trimmed}, nil
	}

	if directSize, e := ParseBytes(trimmed); e == nil {
		if directSize <= 100 {
			return nil, ErrMinFreeSpaceBadValue
		}
		return &MinFreeSpace{Type: AsBytes, Bytes: directSize, Raw: trimmed}, nil
	}

	return nil, ErrMinFreeSpaceBadValue
}
