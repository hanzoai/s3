// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.
//
// Zero-copy ZAP wire messages for the HanzoS3Object service, on the canonical
// zap-proto.io/go runtime. Each variable-length field (string/bytes/list)
// occupies an 8-byte tail pointer slot in the fixed object region; offsets run
// in declaration order. The bytes ARE the message — no struct, no marshal, no
// protobuf.

package objectwire

import (
	zap "zap-proto.io/go"
)

// --- AuthCapability (carried in rpc.Call.Cap) ---

const (
	authCapabilityAccessKeyOff    = 0
	authCapabilitySecretKeyOff    = 8
	authCapabilitySessionTokenOff = 16
	authCapabilitySize            = 24
)

// AuthCapability is a zero-copy view into a ZAP-encoded AuthCapability carried
// in rpc.Call.Cap for per-RPC S3/IAM authorization.
type AuthCapability struct{ o zap.Object }

// WrapAuthCapability parses b and returns a typed view.
func WrapAuthCapability(b []byte) (AuthCapability, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return AuthCapability{}, err
	}
	return AuthCapability{o: m.Root()}, nil
}

func (t AuthCapability) AccessKey() string    { return t.o.Text(authCapabilityAccessKeyOff) }
func (t AuthCapability) SecretKey() string    { return t.o.Text(authCapabilitySecretKeyOff) }
func (t AuthCapability) SessionToken() string { return t.o.Text(authCapabilitySessionTokenOff) }

// AuthCapabilityInput collects fields for NewAuthCapability.
type AuthCapabilityInput struct {
	AccessKey    string
	SecretKey    string
	SessionToken string
}

// NewAuthCapability builds a ZAP-encoded AuthCapability buffer.
func NewAuthCapability(in AuthCapabilityInput) []byte {
	b := zap.NewBuilder(len(in.AccessKey) + len(in.SecretKey) + len(in.SessionToken) + 96)
	ob := b.StartObject(authCapabilitySize)
	ob.SetText(authCapabilityAccessKeyOff, in.AccessKey)
	ob.SetText(authCapabilitySecretKeyOff, in.SecretKey)
	ob.SetText(authCapabilitySessionTokenOff, in.SessionToken)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- MetadataEntry ---

const (
	metadataEntryKeyOff   = 0
	metadataEntryValueOff = 8
	metadataEntrySize     = 16
)

// MetadataEntry is a zero-copy view into one key/value user metadata pair.
type MetadataEntry struct{ o zap.Object }

// WrapMetadataEntry parses b and returns a typed view.
func WrapMetadataEntry(b []byte) (MetadataEntry, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return MetadataEntry{}, err
	}
	return MetadataEntry{o: m.Root()}, nil
}

// MetadataEntryFromObject wraps a zap.Object obtained from List.ObjectAt.
func MetadataEntryFromObject(o zap.Object) MetadataEntry { return MetadataEntry{o: o} }

func (t MetadataEntry) Key() string   { return t.o.Text(metadataEntryKeyOff) }
func (t MetadataEntry) Value() string { return t.o.Text(metadataEntryValueOff) }

// MetadataEntryInput collects one metadata pair.
type MetadataEntryInput struct {
	Key   string
	Value string
}

// NewMetadataEntry builds one ZAP-encoded MetadataEntry.
func NewMetadataEntry(in MetadataEntryInput) []byte {
	b := zap.NewBuilder(len(in.Key) + len(in.Value) + 64)
	ob := b.StartObject(metadataEntrySize)
	ob.SetText(metadataEntryKeyOff, in.Key)
	ob.SetText(metadataEntryValueOff, in.Value)
	ob.FinishAsRoot()
	return b.Finish()
}

func writeMetadataList(b *zap.Builder, ob *zap.ObjectBuilder, fieldOffset int, entries []MetadataEntryInput) {
	if len(entries) == 0 {
		ob.SetList(fieldOffset, 0, 0)
		return
	}
	lb := b.StartList(0)
	for _, e := range entries {
		lb.AddObjectBytes(NewMetadataEntry(e))
	}
	ob.SetList(fieldOffset, lb.FinishOffset(), len(entries))
}

// --- BucketInfo ---

const (
	bucketInfoNameOff             = 0
	bucketInfoCreationDateUnixOff = 8
	bucketInfoSize                = 16
)

// BucketInfo is a zero-copy view into a bucket descriptor.
type BucketInfo struct{ o zap.Object }

// BucketInfoFromObject wraps a zap.Object obtained from List.ObjectAt.
func BucketInfoFromObject(o zap.Object) BucketInfo { return BucketInfo{o: o} }

func (t BucketInfo) Name() string            { return t.o.Text(bucketInfoNameOff) }
func (t BucketInfo) CreationDateUnix() int64 { return t.o.Int64(bucketInfoCreationDateUnixOff) }

// BucketInfoInput collects fields for NewBucketInfo.
type BucketInfoInput struct {
	Name             string
	CreationDateUnix int64
}

// NewBucketInfo builds a ZAP-encoded BucketInfo.
func NewBucketInfo(in BucketInfoInput) []byte {
	b := zap.NewBuilder(len(in.Name) + 64)
	ob := b.StartObject(bucketInfoSize)
	ob.SetText(bucketInfoNameOff, in.Name)
	ob.SetInt64(bucketInfoCreationDateUnixOff, in.CreationDateUnix)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- ObjectInfo ---

const (
	objectInfoKeyOff                = 0
	objectInfoEtagOff               = 8
	objectInfoContentTypeOff        = 16
	objectInfoCacheControlOff       = 24
	objectInfoSizeOff               = 32
	objectInfoLastModifiedUnixOff   = 40
	objectInfoMetadataOff           = 48
	objectInfoLastModifiedUnixNsOff = 56
	objectInfoFixedSize             = 64
)

// ObjectInfo is a zero-copy view into an object metadata descriptor.
type ObjectInfo struct{ o zap.Object }

// ObjectInfoFromObject wraps a zap.Object obtained from List.ObjectAt.
func ObjectInfoFromObject(o zap.Object) ObjectInfo { return ObjectInfo{o: o} }

func (t ObjectInfo) Key() string               { return t.o.Text(objectInfoKeyOff) }
func (t ObjectInfo) Etag() string              { return t.o.Text(objectInfoEtagOff) }
func (t ObjectInfo) ContentType() string       { return t.o.Text(objectInfoContentTypeOff) }
func (t ObjectInfo) CacheControl() string      { return t.o.Text(objectInfoCacheControlOff) }
func (t ObjectInfo) Size() int64               { return t.o.Int64(objectInfoSizeOff) }
func (t ObjectInfo) LastModifiedUnix() int64   { return t.o.Int64(objectInfoLastModifiedUnixOff) }
func (t ObjectInfo) LastModifiedUnixNs() int64 { return t.o.Int64(objectInfoLastModifiedUnixNsOff) }
func (t ObjectInfo) Metadata() zap.List        { return t.o.List(objectInfoMetadataOff) }

// ObjectInfoInput collects fields for NewObjectInfo.
type ObjectInfoInput struct {
	Key                string
	Etag               string
	ContentType        string
	CacheControl       string
	Size               int64
	LastModifiedUnix   int64
	LastModifiedUnixNs int64
	Metadata           []MetadataEntryInput
}

// NewObjectInfo builds a ZAP-encoded ObjectInfo.
func NewObjectInfo(in ObjectInfoInput) []byte {
	b := zap.NewBuilder(len(in.Key) + len(in.Etag) + len(in.ContentType) + 128)
	ob := b.StartObject(objectInfoFixedSize)
	ob.SetText(objectInfoKeyOff, in.Key)
	ob.SetText(objectInfoEtagOff, in.Etag)
	ob.SetText(objectInfoContentTypeOff, in.ContentType)
	ob.SetText(objectInfoCacheControlOff, in.CacheControl)
	ob.SetInt64(objectInfoSizeOff, in.Size)
	ob.SetInt64(objectInfoLastModifiedUnixOff, in.LastModifiedUnix)
	ob.SetInt64(objectInfoLastModifiedUnixNsOff, in.LastModifiedUnixNs)
	writeMetadataList(b, ob, objectInfoMetadataOff, in.Metadata)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- CompletedPart ---

const (
	completedPartNumberOff = 0
	completedPartEtagOff   = 8
	completedPartSize      = 16
)

// CompletedPart is a zero-copy view into one completed multipart part reference.
type CompletedPart struct{ o zap.Object }

// CompletedPartFromObject wraps a zap.Object obtained from List.ObjectAt.
func CompletedPartFromObject(o zap.Object) CompletedPart { return CompletedPart{o: o} }

func (t CompletedPart) PartNumber() uint32 { return t.o.Uint32(completedPartNumberOff) }
func (t CompletedPart) Etag() string       { return t.o.Text(completedPartEtagOff) }

// CompletedPartInput collects fields for NewCompletedPart.
type CompletedPartInput struct {
	PartNumber uint32
	Etag       string
}

// NewCompletedPart builds a ZAP-encoded CompletedPart.
func NewCompletedPart(in CompletedPartInput) []byte {
	b := zap.NewBuilder(len(in.Etag) + 64)
	ob := b.StartObject(completedPartSize)
	ob.SetUint32(completedPartNumberOff, in.PartNumber)
	ob.SetText(completedPartEtagOff, in.Etag)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- PartInfo ---

const (
	partInfoNumberOff           = 0
	partInfoEtagOff             = 8
	partInfoSizeOff             = 16
	partInfoLastModifiedUnixOff = 24
	partInfoFixedSize           = 32
)

// PartInfo is a zero-copy view into an uploaded part descriptor.
type PartInfo struct{ o zap.Object }

// PartInfoFromObject wraps a zap.Object obtained from List.ObjectAt.
func PartInfoFromObject(o zap.Object) PartInfo { return PartInfo{o: o} }

func (t PartInfo) PartNumber() uint32      { return t.o.Uint32(partInfoNumberOff) }
func (t PartInfo) Etag() string            { return t.o.Text(partInfoEtagOff) }
func (t PartInfo) Size() int64             { return t.o.Int64(partInfoSizeOff) }
func (t PartInfo) LastModifiedUnix() int64 { return t.o.Int64(partInfoLastModifiedUnixOff) }

// PartInfoInput collects fields for NewPartInfo.
type PartInfoInput struct {
	PartNumber       uint32
	Etag             string
	Size             int64
	LastModifiedUnix int64
}

// NewPartInfo builds a ZAP-encoded PartInfo.
func NewPartInfo(in PartInfoInput) []byte {
	b := zap.NewBuilder(len(in.Etag) + 64)
	ob := b.StartObject(partInfoFixedSize)
	ob.SetUint32(partInfoNumberOff, in.PartNumber)
	ob.SetText(partInfoEtagOff, in.Etag)
	ob.SetInt64(partInfoSizeOff, in.Size)
	ob.SetInt64(partInfoLastModifiedUnixOff, in.LastModifiedUnix)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 1. GetObjectRequest / GetObjectResponse ---

const (
	getObjectRequestBucketOff      = 0
	getObjectRequestKeyOff         = 8
	getObjectRequestRangeStartOff  = 16
	getObjectRequestRangeEndOff    = 24
	getObjectRequestHasRangeOff    = 32
	getObjectRequestIfMatchOff     = 40
	getObjectRequestIfNoneMatchOff = 48
	getObjectRequestMaxBytesOff    = 56
	getObjectRequestHasMaxBytesOff = 64
	getObjectRequestExactRangeOff  = 65
	getObjectRequestSize           = 72
)

// GetObjectRequest is a zero-copy view into a ZAP-encoded GetObjectRequest.
type GetObjectRequest struct{ o zap.Object }

// WrapGetObjectRequest parses b and returns a typed view.
func WrapGetObjectRequest(b []byte) (GetObjectRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return GetObjectRequest{}, err
	}
	return GetObjectRequest{o: m.Root()}, nil
}

func (t GetObjectRequest) Bucket() string      { return t.o.Text(getObjectRequestBucketOff) }
func (t GetObjectRequest) Key() string         { return t.o.Text(getObjectRequestKeyOff) }
func (t GetObjectRequest) RangeStart() int64   { return t.o.Int64(getObjectRequestRangeStartOff) }
func (t GetObjectRequest) RangeEnd() int64     { return t.o.Int64(getObjectRequestRangeEndOff) }
func (t GetObjectRequest) HasRange() bool      { return t.o.Bool(getObjectRequestHasRangeOff) }
func (t GetObjectRequest) IfMatch() string     { return t.o.Text(getObjectRequestIfMatchOff) }
func (t GetObjectRequest) IfNoneMatch() string { return t.o.Text(getObjectRequestIfNoneMatchOff) }
func (t GetObjectRequest) MaxBytes() int64     { return t.o.Int64(getObjectRequestMaxBytesOff) }
func (t GetObjectRequest) HasMaxBytes() bool   { return t.o.Bool(getObjectRequestHasMaxBytesOff) }
func (t GetObjectRequest) ExactRange() bool    { return t.o.Bool(getObjectRequestExactRangeOff) }

// GetObjectRequestInput collects the field values for NewGetObjectRequest.
type GetObjectRequestInput struct {
	Bucket      string
	Key         string
	HasRange    bool
	RangeStart  int64
	RangeEnd    int64
	IfMatch     string
	IfNoneMatch string
	HasMaxBytes bool
	MaxBytes    int64
	ExactRange  bool
}

// NewGetObjectRequest builds a ZAP-encoded GetObjectRequest and returns the bytes.
func NewGetObjectRequest(in GetObjectRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + len(in.Key) + 128)
	ob := b.StartObject(getObjectRequestSize)
	ob.SetText(getObjectRequestBucketOff, in.Bucket)
	ob.SetText(getObjectRequestKeyOff, in.Key)
	ob.SetInt64(getObjectRequestRangeStartOff, in.RangeStart)
	ob.SetInt64(getObjectRequestRangeEndOff, in.RangeEnd)
	ob.SetBool(getObjectRequestHasRangeOff, in.HasRange)
	ob.SetText(getObjectRequestIfMatchOff, in.IfMatch)
	ob.SetText(getObjectRequestIfNoneMatchOff, in.IfNoneMatch)
	ob.SetInt64(getObjectRequestMaxBytesOff, in.MaxBytes)
	ob.SetBool(getObjectRequestHasMaxBytesOff, in.HasMaxBytes)
	ob.SetBool(getObjectRequestExactRangeOff, in.ExactRange)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	getObjectResponseDataOff               = 0
	getObjectResponseContentTypeOff        = 8
	getObjectResponseEtagOff               = 16
	getObjectResponseCacheControlOff       = 24
	getObjectResponseSizeOff               = 32
	getObjectResponseLastModifiedUnixOff   = 40
	getObjectResponseMetadataOff           = 48
	getObjectResponseContentRangeStartOff  = 56
	getObjectResponseContentRangeEndOff    = 64
	getObjectResponseIsPartialOff          = 72
	getObjectResponseLastModifiedUnixNsOff = 80
	getObjectResponseSize                  = 88
)

// GetObjectResponse is a zero-copy view into a ZAP-encoded GetObjectResponse.
type GetObjectResponse struct{ o zap.Object }

// WrapGetObjectResponse parses b and returns a typed view.
func WrapGetObjectResponse(b []byte) (GetObjectResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return GetObjectResponse{}, err
	}
	return GetObjectResponse{o: m.Root()}, nil
}

func (t GetObjectResponse) Data() []byte         { return t.o.Bytes(getObjectResponseDataOff) }
func (t GetObjectResponse) ContentType() string  { return t.o.Text(getObjectResponseContentTypeOff) }
func (t GetObjectResponse) Etag() string         { return t.o.Text(getObjectResponseEtagOff) }
func (t GetObjectResponse) CacheControl() string { return t.o.Text(getObjectResponseCacheControlOff) }
func (t GetObjectResponse) Size() int64          { return t.o.Int64(getObjectResponseSizeOff) }
func (t GetObjectResponse) LastModifiedUnix() int64 {
	return t.o.Int64(getObjectResponseLastModifiedUnixOff)
}
func (t GetObjectResponse) LastModifiedUnixNs() int64 {
	return t.o.Int64(getObjectResponseLastModifiedUnixNsOff)
}
func (t GetObjectResponse) Metadata() zap.List { return t.o.List(getObjectResponseMetadataOff) }
func (t GetObjectResponse) ContentRangeStart() int64 {
	return t.o.Int64(getObjectResponseContentRangeStartOff)
}
func (t GetObjectResponse) ContentRangeEnd() int64 {
	return t.o.Int64(getObjectResponseContentRangeEndOff)
}
func (t GetObjectResponse) IsPartial() bool { return t.o.Bool(getObjectResponseIsPartialOff) }

// GetObjectResponseInput collects the field values for NewGetObjectResponse.
type GetObjectResponseInput struct {
	Data               []byte
	ContentType        string
	Etag               string
	CacheControl       string
	Size               int64
	LastModifiedUnix   int64
	LastModifiedUnixNs int64
	Metadata           []MetadataEntryInput
	ContentRangeStart  int64
	ContentRangeEnd    int64
	IsPartial          bool
}

// NewGetObjectResponse builds a ZAP-encoded GetObjectResponse and returns the bytes.
func NewGetObjectResponse(in GetObjectResponseInput) []byte {
	b := zap.NewBuilder(len(in.Data) + len(in.ContentType) + len(in.Etag) + len(in.CacheControl) + 512)
	ob := b.StartObject(getObjectResponseSize)
	ob.SetBytes(getObjectResponseDataOff, in.Data)
	ob.SetText(getObjectResponseContentTypeOff, in.ContentType)
	ob.SetText(getObjectResponseEtagOff, in.Etag)
	ob.SetText(getObjectResponseCacheControlOff, in.CacheControl)
	ob.SetInt64(getObjectResponseSizeOff, in.Size)
	ob.SetInt64(getObjectResponseLastModifiedUnixOff, in.LastModifiedUnix)
	ob.SetInt64(getObjectResponseLastModifiedUnixNsOff, in.LastModifiedUnixNs)
	writeMetadataList(b, ob, getObjectResponseMetadataOff, in.Metadata)
	ob.SetInt64(getObjectResponseContentRangeStartOff, in.ContentRangeStart)
	ob.SetInt64(getObjectResponseContentRangeEndOff, in.ContentRangeEnd)
	ob.SetBool(getObjectResponseIsPartialOff, in.IsPartial)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 2. PutObjectRequest / PutObjectResponse ---

const (
	putObjectRequestBucketOff       = 0
	putObjectRequestKeyOff          = 8
	putObjectRequestDataOff         = 16
	putObjectRequestContentTypeOff  = 24
	putObjectRequestCacheControlOff = 32
	putObjectRequestMetadataOff     = 40
	putObjectRequestIfMatchOff      = 48
	putObjectRequestIfNoneMatchOff  = 56
	putObjectRequestSize            = 64
)

// PutObjectRequest is a zero-copy view into a ZAP-encoded PutObjectRequest.
type PutObjectRequest struct{ o zap.Object }

// WrapPutObjectRequest parses b and returns a typed view.
func WrapPutObjectRequest(b []byte) (PutObjectRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return PutObjectRequest{}, err
	}
	return PutObjectRequest{o: m.Root()}, nil
}

func (t PutObjectRequest) Bucket() string       { return t.o.Text(putObjectRequestBucketOff) }
func (t PutObjectRequest) Key() string          { return t.o.Text(putObjectRequestKeyOff) }
func (t PutObjectRequest) Data() []byte         { return t.o.Bytes(putObjectRequestDataOff) }
func (t PutObjectRequest) ContentType() string  { return t.o.Text(putObjectRequestContentTypeOff) }
func (t PutObjectRequest) CacheControl() string { return t.o.Text(putObjectRequestCacheControlOff) }
func (t PutObjectRequest) Metadata() zap.List   { return t.o.List(putObjectRequestMetadataOff) }
func (t PutObjectRequest) IfMatch() string      { return t.o.Text(putObjectRequestIfMatchOff) }
func (t PutObjectRequest) IfNoneMatch() string  { return t.o.Text(putObjectRequestIfNoneMatchOff) }

// PutObjectRequestInput collects the field values for NewPutObjectRequest.
type PutObjectRequestInput struct {
	Bucket       string
	Key          string
	Data         []byte
	ContentType  string
	CacheControl string
	Metadata     []MetadataEntryInput
	IfMatch      string
	IfNoneMatch  string
}

// NewPutObjectRequest builds a ZAP-encoded PutObjectRequest and returns the bytes.
func NewPutObjectRequest(in PutObjectRequestInput) []byte {
	b := zap.NewBuilder(len(in.Data) + len(in.Bucket) + len(in.Key) + len(in.ContentType) + len(in.CacheControl) + len(in.IfMatch) + len(in.IfNoneMatch) + 512)
	ob := b.StartObject(putObjectRequestSize)
	ob.SetText(putObjectRequestBucketOff, in.Bucket)
	ob.SetText(putObjectRequestKeyOff, in.Key)
	ob.SetBytes(putObjectRequestDataOff, in.Data)
	ob.SetText(putObjectRequestContentTypeOff, in.ContentType)
	ob.SetText(putObjectRequestCacheControlOff, in.CacheControl)
	writeMetadataList(b, ob, putObjectRequestMetadataOff, in.Metadata)
	ob.SetText(putObjectRequestIfMatchOff, in.IfMatch)
	ob.SetText(putObjectRequestIfNoneMatchOff, in.IfNoneMatch)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	putObjectResponseEtagOff               = 0
	putObjectResponseSizeOff               = 8
	putObjectResponseLastModifiedUnixOff   = 16
	putObjectResponseLastModifiedUnixNsOff = 24
	putObjectResponseSize                  = 32
)

// PutObjectResponse is a zero-copy view into a ZAP-encoded PutObjectResponse.
type PutObjectResponse struct{ o zap.Object }

// WrapPutObjectResponse parses b and returns a typed view.
func WrapPutObjectResponse(b []byte) (PutObjectResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return PutObjectResponse{}, err
	}
	return PutObjectResponse{o: m.Root()}, nil
}

func (t PutObjectResponse) Etag() string { return t.o.Text(putObjectResponseEtagOff) }
func (t PutObjectResponse) Size() int64  { return t.o.Int64(putObjectResponseSizeOff) }
func (t PutObjectResponse) LastModifiedUnix() int64 {
	return t.o.Int64(putObjectResponseLastModifiedUnixOff)
}
func (t PutObjectResponse) LastModifiedUnixNs() int64 {
	return t.o.Int64(putObjectResponseLastModifiedUnixNsOff)
}

// PutObjectResponseInput collects the field values for NewPutObjectResponse.
type PutObjectResponseInput struct {
	Etag               string
	Size               int64
	LastModifiedUnix   int64
	LastModifiedUnixNs int64
}

// NewPutObjectResponse builds a ZAP-encoded PutObjectResponse and returns the bytes.
func NewPutObjectResponse(in PutObjectResponseInput) []byte {
	b := zap.NewBuilder(128)
	ob := b.StartObject(putObjectResponseSize)
	ob.SetText(putObjectResponseEtagOff, in.Etag)
	ob.SetInt64(putObjectResponseSizeOff, in.Size)
	ob.SetInt64(putObjectResponseLastModifiedUnixOff, in.LastModifiedUnix)
	ob.SetInt64(putObjectResponseLastModifiedUnixNsOff, in.LastModifiedUnixNs)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 3. BucketExistsRequest / BucketExistsResponse ---

const (
	bucketExistsRequestBucketOff = 0
	bucketExistsRequestSize      = 8
)

type BucketExistsRequest struct{ o zap.Object }

func WrapBucketExistsRequest(b []byte) (BucketExistsRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return BucketExistsRequest{}, err
	}
	return BucketExistsRequest{o: m.Root()}, nil
}

func (t BucketExistsRequest) Bucket() string { return t.o.Text(bucketExistsRequestBucketOff) }

type BucketExistsRequestInput struct {
	Bucket string
}

func NewBucketExistsRequest(in BucketExistsRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + 64)
	ob := b.StartObject(bucketExistsRequestSize)
	ob.SetText(bucketExistsRequestBucketOff, in.Bucket)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	bucketExistsResponseExistsOff = 0
	bucketExistsResponseSize      = 8
)

type BucketExistsResponse struct{ o zap.Object }

func WrapBucketExistsResponse(b []byte) (BucketExistsResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return BucketExistsResponse{}, err
	}
	return BucketExistsResponse{o: m.Root()}, nil
}

func (t BucketExistsResponse) Exists() bool { return t.o.Bool(bucketExistsResponseExistsOff) }

type BucketExistsResponseInput struct {
	Exists bool
}

func NewBucketExistsResponse(in BucketExistsResponseInput) []byte {
	b := zap.NewBuilder(64)
	ob := b.StartObject(bucketExistsResponseSize)
	ob.SetBool(bucketExistsResponseExistsOff, in.Exists)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 4. MakeBucketRequest / MakeBucketResponse ---

const (
	makeBucketRequestBucketOff = 0
	makeBucketRequestRegionOff = 8
	makeBucketRequestSize      = 16
)

type MakeBucketRequest struct{ o zap.Object }

func WrapMakeBucketRequest(b []byte) (MakeBucketRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return MakeBucketRequest{}, err
	}
	return MakeBucketRequest{o: m.Root()}, nil
}

func (t MakeBucketRequest) Bucket() string { return t.o.Text(makeBucketRequestBucketOff) }
func (t MakeBucketRequest) Region() string { return t.o.Text(makeBucketRequestRegionOff) }

type MakeBucketRequestInput struct {
	Bucket string
	Region string
}

func NewMakeBucketRequest(in MakeBucketRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + len(in.Region) + 64)
	ob := b.StartObject(makeBucketRequestSize)
	ob.SetText(makeBucketRequestBucketOff, in.Bucket)
	ob.SetText(makeBucketRequestRegionOff, in.Region)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	makeBucketResponseCreatedOff = 0
	makeBucketResponseSize       = 8
)

type MakeBucketResponse struct{ o zap.Object }

func WrapMakeBucketResponse(b []byte) (MakeBucketResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return MakeBucketResponse{}, err
	}
	return MakeBucketResponse{o: m.Root()}, nil
}

func (t MakeBucketResponse) Created() bool { return t.o.Bool(makeBucketResponseCreatedOff) }

type MakeBucketResponseInput struct {
	Created bool
}

func NewMakeBucketResponse(in MakeBucketResponseInput) []byte {
	b := zap.NewBuilder(64)
	ob := b.StartObject(makeBucketResponseSize)
	ob.SetBool(makeBucketResponseCreatedOff, in.Created)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 5. ListBucketsRequest / ListBucketsResponse ---

const listBucketsRequestSize = 8

type ListBucketsRequest struct{ o zap.Object }

func WrapListBucketsRequest(b []byte) (ListBucketsRequest, error) {
	if len(b) == 0 {
		return ListBucketsRequest{}, nil
	}
	m, err := zap.Parse(b)
	if err != nil {
		return ListBucketsRequest{}, err
	}
	return ListBucketsRequest{o: m.Root()}, nil
}

func NewListBucketsRequest() []byte {
	b := zap.NewBuilder(64)
	ob := b.StartObject(listBucketsRequestSize)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	listBucketsResponseBucketsOff = 0
	listBucketsResponseSize       = 8
)

type ListBucketsResponse struct{ o zap.Object }

func WrapListBucketsResponse(b []byte) (ListBucketsResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return ListBucketsResponse{}, err
	}
	return ListBucketsResponse{o: m.Root()}, nil
}

func (t ListBucketsResponse) Buckets() zap.List { return t.o.List(listBucketsResponseBucketsOff) }

type ListBucketsResponseInput struct {
	Buckets []BucketInfoInput
}

func NewListBucketsResponse(in ListBucketsResponseInput) []byte {
	b := zap.NewBuilder(len(in.Buckets)*64 + 64)
	ob := b.StartObject(listBucketsResponseSize)
	if len(in.Buckets) > 0 {
		lb := b.StartList(0)
		for _, bk := range in.Buckets {
			lb.AddObjectBytes(NewBucketInfo(bk))
		}
		ob.SetList(listBucketsResponseBucketsOff, lb.FinishOffset(), len(in.Buckets))
	} else {
		ob.SetList(listBucketsResponseBucketsOff, 0, 0)
	}
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 6. RemoveBucketRequest / RemoveBucketResponse ---

const (
	removeBucketRequestBucketOff = 0
	removeBucketRequestForceOff  = 8
	removeBucketRequestSize      = 16
)

type RemoveBucketRequest struct{ o zap.Object }

func WrapRemoveBucketRequest(b []byte) (RemoveBucketRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return RemoveBucketRequest{}, err
	}
	return RemoveBucketRequest{o: m.Root()}, nil
}

func (t RemoveBucketRequest) Bucket() string { return t.o.Text(removeBucketRequestBucketOff) }
func (t RemoveBucketRequest) Force() bool    { return t.o.Bool(removeBucketRequestForceOff) }

type RemoveBucketRequestInput struct {
	Bucket string
	Force  bool
}

func NewRemoveBucketRequest(in RemoveBucketRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + 64)
	ob := b.StartObject(removeBucketRequestSize)
	ob.SetText(removeBucketRequestBucketOff, in.Bucket)
	ob.SetBool(removeBucketRequestForceOff, in.Force)
	ob.FinishAsRoot()
	return b.Finish()
}

const removeBucketResponseSize = 8

type RemoveBucketResponse struct{ o zap.Object }

func WrapRemoveBucketResponse(b []byte) (RemoveBucketResponse, error) {
	if len(b) == 0 {
		return RemoveBucketResponse{}, nil
	}
	m, err := zap.Parse(b)
	if err != nil {
		return RemoveBucketResponse{}, err
	}
	return RemoveBucketResponse{o: m.Root()}, nil
}

func NewRemoveBucketResponse() []byte {
	b := zap.NewBuilder(64)
	ob := b.StartObject(removeBucketResponseSize)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 7. StatObjectRequest / StatObjectResponse ---

const (
	statObjectRequestBucketOff = 0
	statObjectRequestKeyOff    = 8
	statObjectRequestSize      = 16
)

type StatObjectRequest struct{ o zap.Object }

func WrapStatObjectRequest(b []byte) (StatObjectRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return StatObjectRequest{}, err
	}
	return StatObjectRequest{o: m.Root()}, nil
}

func (t StatObjectRequest) Bucket() string { return t.o.Text(statObjectRequestBucketOff) }
func (t StatObjectRequest) Key() string    { return t.o.Text(statObjectRequestKeyOff) }

type StatObjectRequestInput struct {
	Bucket string
	Key    string
}

func NewStatObjectRequest(in StatObjectRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + len(in.Key) + 64)
	ob := b.StartObject(statObjectRequestSize)
	ob.SetText(statObjectRequestBucketOff, in.Bucket)
	ob.SetText(statObjectRequestKeyOff, in.Key)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	statObjectResponseKeyOff                = 0
	statObjectResponseEtagOff               = 8
	statObjectResponseContentTypeOff        = 16
	statObjectResponseCacheControlOff       = 24
	statObjectResponseSizeOff               = 32
	statObjectResponseLastModifiedUnixOff   = 40
	statObjectResponseMetadataOff           = 48
	statObjectResponseLastModifiedUnixNsOff = 56
	statObjectResponseSize                  = 64
)

type StatObjectResponse struct{ o zap.Object }

func WrapStatObjectResponse(b []byte) (StatObjectResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return StatObjectResponse{}, err
	}
	return StatObjectResponse{o: m.Root()}, nil
}

func (t StatObjectResponse) Key() string          { return t.o.Text(statObjectResponseKeyOff) }
func (t StatObjectResponse) Etag() string         { return t.o.Text(statObjectResponseEtagOff) }
func (t StatObjectResponse) ContentType() string  { return t.o.Text(statObjectResponseContentTypeOff) }
func (t StatObjectResponse) CacheControl() string { return t.o.Text(statObjectResponseCacheControlOff) }
func (t StatObjectResponse) Size() int64          { return t.o.Int64(statObjectResponseSizeOff) }
func (t StatObjectResponse) LastModifiedUnix() int64 {
	return t.o.Int64(statObjectResponseLastModifiedUnixOff)
}
func (t StatObjectResponse) LastModifiedUnixNs() int64 {
	return t.o.Int64(statObjectResponseLastModifiedUnixNsOff)
}
func (t StatObjectResponse) Metadata() zap.List { return t.o.List(statObjectResponseMetadataOff) }

type StatObjectResponseInput = ObjectInfoInput

func NewStatObjectResponse(in StatObjectResponseInput) []byte {
	b := zap.NewBuilder(len(in.Key) + len(in.Etag) + len(in.ContentType) + 128)
	ob := b.StartObject(statObjectResponseSize)
	ob.SetText(statObjectResponseKeyOff, in.Key)
	ob.SetText(statObjectResponseEtagOff, in.Etag)
	ob.SetText(statObjectResponseContentTypeOff, in.ContentType)
	ob.SetText(statObjectResponseCacheControlOff, in.CacheControl)
	ob.SetInt64(statObjectResponseSizeOff, in.Size)
	ob.SetInt64(statObjectResponseLastModifiedUnixOff, in.LastModifiedUnix)
	ob.SetInt64(statObjectResponseLastModifiedUnixNsOff, in.LastModifiedUnixNs)
	writeMetadataList(b, ob, statObjectResponseMetadataOff, in.Metadata)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 8. DeleteObjectRequest / DeleteObjectResponse ---

const (
	deleteObjectRequestBucketOff = 0
	deleteObjectRequestKeyOff    = 8
	deleteObjectRequestSize      = 16
)

type DeleteObjectRequest struct{ o zap.Object }

func WrapDeleteObjectRequest(b []byte) (DeleteObjectRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return DeleteObjectRequest{}, err
	}
	return DeleteObjectRequest{o: m.Root()}, nil
}

func (t DeleteObjectRequest) Bucket() string { return t.o.Text(deleteObjectRequestBucketOff) }
func (t DeleteObjectRequest) Key() string    { return t.o.Text(deleteObjectRequestKeyOff) }

type DeleteObjectRequestInput struct {
	Bucket string
	Key    string
}

func NewDeleteObjectRequest(in DeleteObjectRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + len(in.Key) + 64)
	ob := b.StartObject(deleteObjectRequestSize)
	ob.SetText(deleteObjectRequestBucketOff, in.Bucket)
	ob.SetText(deleteObjectRequestKeyOff, in.Key)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	deleteObjectResponseDeletedOff = 0
	deleteObjectResponseSize       = 8
)

type DeleteObjectResponse struct{ o zap.Object }

func WrapDeleteObjectResponse(b []byte) (DeleteObjectResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return DeleteObjectResponse{}, err
	}
	return DeleteObjectResponse{o: m.Root()}, nil
}

func (t DeleteObjectResponse) Deleted() bool { return t.o.Bool(deleteObjectResponseDeletedOff) }

type DeleteObjectResponseInput struct {
	Deleted bool
}

func NewDeleteObjectResponse(in DeleteObjectResponseInput) []byte {
	b := zap.NewBuilder(64)
	ob := b.StartObject(deleteObjectResponseSize)
	ob.SetBool(deleteObjectResponseDeletedOff, in.Deleted)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 9. ListObjectsRequest / ListObjectsResponse ---

const (
	listObjectsRequestBucketOff    = 0
	listObjectsRequestPrefixOff    = 8
	listObjectsRequestDelimiterOff = 16
	listObjectsRequestMarkerOff    = 24
	listObjectsRequestMaxKeysOff   = 32
	listObjectsRequestSize         = 40
)

type ListObjectsRequest struct{ o zap.Object }

func WrapListObjectsRequest(b []byte) (ListObjectsRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return ListObjectsRequest{}, err
	}
	return ListObjectsRequest{o: m.Root()}, nil
}

func (t ListObjectsRequest) Bucket() string    { return t.o.Text(listObjectsRequestBucketOff) }
func (t ListObjectsRequest) Prefix() string    { return t.o.Text(listObjectsRequestPrefixOff) }
func (t ListObjectsRequest) Delimiter() string { return t.o.Text(listObjectsRequestDelimiterOff) }
func (t ListObjectsRequest) Marker() string    { return t.o.Text(listObjectsRequestMarkerOff) }
func (t ListObjectsRequest) MaxKeys() uint32   { return t.o.Uint32(listObjectsRequestMaxKeysOff) }

type ListObjectsRequestInput struct {
	Bucket    string
	Prefix    string
	Delimiter string
	Marker    string
	MaxKeys   uint32
}

func NewListObjectsRequest(in ListObjectsRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + len(in.Prefix) + len(in.Marker) + 128)
	ob := b.StartObject(listObjectsRequestSize)
	ob.SetText(listObjectsRequestBucketOff, in.Bucket)
	ob.SetText(listObjectsRequestPrefixOff, in.Prefix)
	ob.SetText(listObjectsRequestDelimiterOff, in.Delimiter)
	ob.SetText(listObjectsRequestMarkerOff, in.Marker)
	ob.SetUint32(listObjectsRequestMaxKeysOff, in.MaxKeys)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	listObjectsResponseObjectsOff        = 0
	listObjectsResponseCommonPrefixesOff = 8
	listObjectsResponseNextMarkerOff     = 16
	listObjectsResponseIsTruncatedOff    = 24
	listObjectsResponseSize              = 32
)

type ListObjectsResponse struct{ o zap.Object }

func WrapListObjectsResponse(b []byte) (ListObjectsResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return ListObjectsResponse{}, err
	}
	return ListObjectsResponse{o: m.Root()}, nil
}

func (t ListObjectsResponse) Objects() zap.List { return t.o.List(listObjectsResponseObjectsOff) }
func (t ListObjectsResponse) CommonPrefixes() zap.List {
	return t.o.List(listObjectsResponseCommonPrefixesOff)
}
func (t ListObjectsResponse) NextMarker() string { return t.o.Text(listObjectsResponseNextMarkerOff) }
func (t ListObjectsResponse) IsTruncated() bool  { return t.o.Bool(listObjectsResponseIsTruncatedOff) }

type ListObjectsResponseInput struct {
	Objects        []ObjectInfoInput
	CommonPrefixes []string
	NextMarker     string
	IsTruncated    bool
}

func NewListObjectsResponse(in ListObjectsResponseInput) []byte {
	b := zap.NewBuilder(len(in.Objects)*128 + len(in.CommonPrefixes)*32 + 128)
	ob := b.StartObject(listObjectsResponseSize)
	if len(in.Objects) > 0 {
		lb := b.StartList(0)
		for _, obj := range in.Objects {
			lb.AddObjectBytes(NewObjectInfo(obj))
		}
		ob.SetList(listObjectsResponseObjectsOff, lb.FinishOffset(), len(in.Objects))
	} else {
		ob.SetList(listObjectsResponseObjectsOff, 0, 0)
	}
	if len(in.CommonPrefixes) > 0 {
		lb := b.StartList(0)
		for _, cp := range in.CommonPrefixes {
			lb.AddObjectBytes([]byte(cp))
		}
		ob.SetList(listObjectsResponseCommonPrefixesOff, lb.FinishOffset(), len(in.CommonPrefixes))
	} else {
		ob.SetList(listObjectsResponseCommonPrefixesOff, 0, 0)
	}
	ob.SetText(listObjectsResponseNextMarkerOff, in.NextMarker)
	ob.SetBool(listObjectsResponseIsTruncatedOff, in.IsTruncated)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 10. CreateMultipartUploadRequest / CreateMultipartUploadResponse ---

const (
	createMultipartUploadRequestBucketOff       = 0
	createMultipartUploadRequestKeyOff          = 8
	createMultipartUploadRequestContentTypeOff  = 16
	createMultipartUploadRequestCacheControlOff = 24
	createMultipartUploadRequestMetadataOff     = 32
	createMultipartUploadRequestSize            = 40
)

type CreateMultipartUploadRequest struct{ o zap.Object }

func WrapCreateMultipartUploadRequest(b []byte) (CreateMultipartUploadRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return CreateMultipartUploadRequest{}, err
	}
	return CreateMultipartUploadRequest{o: m.Root()}, nil
}

func (t CreateMultipartUploadRequest) Bucket() string {
	return t.o.Text(createMultipartUploadRequestBucketOff)
}
func (t CreateMultipartUploadRequest) Key() string {
	return t.o.Text(createMultipartUploadRequestKeyOff)
}
func (t CreateMultipartUploadRequest) ContentType() string {
	return t.o.Text(createMultipartUploadRequestContentTypeOff)
}
func (t CreateMultipartUploadRequest) CacheControl() string {
	return t.o.Text(createMultipartUploadRequestCacheControlOff)
}
func (t CreateMultipartUploadRequest) Metadata() zap.List {
	return t.o.List(createMultipartUploadRequestMetadataOff)
}

type CreateMultipartUploadRequestInput struct {
	Bucket       string
	Key          string
	ContentType  string
	CacheControl string
	Metadata     []MetadataEntryInput
}

func NewCreateMultipartUploadRequest(in CreateMultipartUploadRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + len(in.Key) + 128)
	ob := b.StartObject(createMultipartUploadRequestSize)
	ob.SetText(createMultipartUploadRequestBucketOff, in.Bucket)
	ob.SetText(createMultipartUploadRequestKeyOff, in.Key)
	ob.SetText(createMultipartUploadRequestContentTypeOff, in.ContentType)
	ob.SetText(createMultipartUploadRequestCacheControlOff, in.CacheControl)
	writeMetadataList(b, ob, createMultipartUploadRequestMetadataOff, in.Metadata)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	createMultipartUploadResponseUploadIdOff = 0
	createMultipartUploadResponseSize        = 8
)

type CreateMultipartUploadResponse struct{ o zap.Object }

func WrapCreateMultipartUploadResponse(b []byte) (CreateMultipartUploadResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return CreateMultipartUploadResponse{}, err
	}
	return CreateMultipartUploadResponse{o: m.Root()}, nil
}

func (t CreateMultipartUploadResponse) UploadId() string {
	return t.o.Text(createMultipartUploadResponseUploadIdOff)
}

type CreateMultipartUploadResponseInput struct {
	UploadId string
}

func NewCreateMultipartUploadResponse(in CreateMultipartUploadResponseInput) []byte {
	b := zap.NewBuilder(len(in.UploadId) + 64)
	ob := b.StartObject(createMultipartUploadResponseSize)
	ob.SetText(createMultipartUploadResponseUploadIdOff, in.UploadId)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 11. UploadPartRequest / UploadPartResponse ---

const (
	uploadPartRequestBucketOff     = 0
	uploadPartRequestKeyOff        = 8
	uploadPartRequestUploadIdOff   = 16
	uploadPartRequestDataOff       = 24
	uploadPartRequestPartNumberOff = 32
	uploadPartRequestSize          = 40
)

type UploadPartRequest struct{ o zap.Object }

func WrapUploadPartRequest(b []byte) (UploadPartRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return UploadPartRequest{}, err
	}
	return UploadPartRequest{o: m.Root()}, nil
}

func (t UploadPartRequest) Bucket() string     { return t.o.Text(uploadPartRequestBucketOff) }
func (t UploadPartRequest) Key() string        { return t.o.Text(uploadPartRequestKeyOff) }
func (t UploadPartRequest) UploadId() string   { return t.o.Text(uploadPartRequestUploadIdOff) }
func (t UploadPartRequest) Data() []byte       { return t.o.Bytes(uploadPartRequestDataOff) }
func (t UploadPartRequest) PartNumber() uint32 { return t.o.Uint32(uploadPartRequestPartNumberOff) }

type UploadPartRequestInput struct {
	Bucket     string
	Key        string
	UploadId   string
	PartNumber uint32
	Data       []byte
}

func NewUploadPartRequest(in UploadPartRequestInput) []byte {
	b := zap.NewBuilder(len(in.Data) + len(in.Bucket) + len(in.Key) + len(in.UploadId) + 128)
	ob := b.StartObject(uploadPartRequestSize)
	ob.SetText(uploadPartRequestBucketOff, in.Bucket)
	ob.SetText(uploadPartRequestKeyOff, in.Key)
	ob.SetText(uploadPartRequestUploadIdOff, in.UploadId)
	ob.SetBytes(uploadPartRequestDataOff, in.Data)
	ob.SetUint32(uploadPartRequestPartNumberOff, in.PartNumber)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	uploadPartResponseEtagOff = 0
	uploadPartResponseSizeOff = 8
	uploadPartResponseSize    = 16
)

type UploadPartResponse struct{ o zap.Object }

func WrapUploadPartResponse(b []byte) (UploadPartResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return UploadPartResponse{}, err
	}
	return UploadPartResponse{o: m.Root()}, nil
}

func (t UploadPartResponse) Etag() string { return t.o.Text(uploadPartResponseEtagOff) }
func (t UploadPartResponse) Size() int64  { return t.o.Int64(uploadPartResponseSizeOff) }

type UploadPartResponseInput struct {
	Etag string
	Size int64
}

func NewUploadPartResponse(in UploadPartResponseInput) []byte {
	b := zap.NewBuilder(len(in.Etag) + 64)
	ob := b.StartObject(uploadPartResponseSize)
	ob.SetText(uploadPartResponseEtagOff, in.Etag)
	ob.SetInt64(uploadPartResponseSizeOff, in.Size)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 12. CompleteMultipartUploadRequest / CompleteMultipartUploadResponse ---

const (
	completeMultipartUploadRequestBucketOff   = 0
	completeMultipartUploadRequestKeyOff      = 8
	completeMultipartUploadRequestUploadIdOff = 16
	completeMultipartUploadRequestPartsOff    = 24
	completeMultipartUploadRequestSize        = 32
)

type CompleteMultipartUploadRequest struct{ o zap.Object }

func WrapCompleteMultipartUploadRequest(b []byte) (CompleteMultipartUploadRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return CompleteMultipartUploadRequest{}, err
	}
	return CompleteMultipartUploadRequest{o: m.Root()}, nil
}

func (t CompleteMultipartUploadRequest) Bucket() string {
	return t.o.Text(completeMultipartUploadRequestBucketOff)
}
func (t CompleteMultipartUploadRequest) Key() string {
	return t.o.Text(completeMultipartUploadRequestKeyOff)
}
func (t CompleteMultipartUploadRequest) UploadId() string {
	return t.o.Text(completeMultipartUploadRequestUploadIdOff)
}
func (t CompleteMultipartUploadRequest) Parts() zap.List {
	return t.o.List(completeMultipartUploadRequestPartsOff)
}

type CompleteMultipartUploadRequestInput struct {
	Bucket   string
	Key      string
	UploadId string
	Parts    []CompletedPartInput
}

func NewCompleteMultipartUploadRequest(in CompleteMultipartUploadRequestInput) []byte {
	b := zap.NewBuilder(len(in.Parts)*64 + 128)
	ob := b.StartObject(completeMultipartUploadRequestSize)
	ob.SetText(completeMultipartUploadRequestBucketOff, in.Bucket)
	ob.SetText(completeMultipartUploadRequestKeyOff, in.Key)
	ob.SetText(completeMultipartUploadRequestUploadIdOff, in.UploadId)
	if len(in.Parts) > 0 {
		lb := b.StartList(0)
		for _, p := range in.Parts {
			lb.AddObjectBytes(NewCompletedPart(p))
		}
		ob.SetList(completeMultipartUploadRequestPartsOff, lb.FinishOffset(), len(in.Parts))
	} else {
		ob.SetList(completeMultipartUploadRequestPartsOff, 0, 0)
	}
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	completeMultipartUploadResponseEtagOff               = 0
	completeMultipartUploadResponseSizeOff               = 8
	completeMultipartUploadResponseLastModifiedUnixOff   = 16
	completeMultipartUploadResponseLastModifiedUnixNsOff = 24
	completeMultipartUploadResponseSize                  = 32
)

type CompleteMultipartUploadResponse struct{ o zap.Object }

func WrapCompleteMultipartUploadResponse(b []byte) (CompleteMultipartUploadResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return CompleteMultipartUploadResponse{}, err
	}
	return CompleteMultipartUploadResponse{o: m.Root()}, nil
}

func (t CompleteMultipartUploadResponse) Etag() string {
	return t.o.Text(completeMultipartUploadResponseEtagOff)
}
func (t CompleteMultipartUploadResponse) Size() int64 {
	return t.o.Int64(completeMultipartUploadResponseSizeOff)
}
func (t CompleteMultipartUploadResponse) LastModifiedUnix() int64 {
	return t.o.Int64(completeMultipartUploadResponseLastModifiedUnixOff)
}
func (t CompleteMultipartUploadResponse) LastModifiedUnixNs() int64 {
	return t.o.Int64(completeMultipartUploadResponseLastModifiedUnixNsOff)
}

type CompleteMultipartUploadResponseInput struct {
	Etag               string
	Size               int64
	LastModifiedUnix   int64
	LastModifiedUnixNs int64
}

func NewCompleteMultipartUploadResponse(in CompleteMultipartUploadResponseInput) []byte {
	b := zap.NewBuilder(len(in.Etag) + 64)
	ob := b.StartObject(completeMultipartUploadResponseSize)
	ob.SetText(completeMultipartUploadResponseEtagOff, in.Etag)
	ob.SetInt64(completeMultipartUploadResponseSizeOff, in.Size)
	ob.SetInt64(completeMultipartUploadResponseLastModifiedUnixOff, in.LastModifiedUnix)
	ob.SetInt64(completeMultipartUploadResponseLastModifiedUnixNsOff, in.LastModifiedUnixNs)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 13. AbortMultipartUploadRequest / AbortMultipartUploadResponse ---

const (
	abortMultipartUploadRequestBucketOff   = 0
	abortMultipartUploadRequestKeyOff      = 8
	abortMultipartUploadRequestUploadIdOff = 16
	abortMultipartUploadRequestSize        = 24
)

type AbortMultipartUploadRequest struct{ o zap.Object }

func WrapAbortMultipartUploadRequest(b []byte) (AbortMultipartUploadRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return AbortMultipartUploadRequest{}, err
	}
	return AbortMultipartUploadRequest{o: m.Root()}, nil
}

func (t AbortMultipartUploadRequest) Bucket() string {
	return t.o.Text(abortMultipartUploadRequestBucketOff)
}
func (t AbortMultipartUploadRequest) Key() string { return t.o.Text(abortMultipartUploadRequestKeyOff) }
func (t AbortMultipartUploadRequest) UploadId() string {
	return t.o.Text(abortMultipartUploadRequestUploadIdOff)
}

type AbortMultipartUploadRequestInput struct {
	Bucket   string
	Key      string
	UploadId string
}

func NewAbortMultipartUploadRequest(in AbortMultipartUploadRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + len(in.Key) + len(in.UploadId) + 64)
	ob := b.StartObject(abortMultipartUploadRequestSize)
	ob.SetText(abortMultipartUploadRequestBucketOff, in.Bucket)
	ob.SetText(abortMultipartUploadRequestKeyOff, in.Key)
	ob.SetText(abortMultipartUploadRequestUploadIdOff, in.UploadId)
	ob.FinishAsRoot()
	return b.Finish()
}

const abortMultipartUploadResponseSize = 8

type AbortMultipartUploadResponse struct{ o zap.Object }

func WrapAbortMultipartUploadResponse(b []byte) (AbortMultipartUploadResponse, error) {
	if len(b) == 0 {
		return AbortMultipartUploadResponse{}, nil
	}
	m, err := zap.Parse(b)
	if err != nil {
		return AbortMultipartUploadResponse{}, err
	}
	return AbortMultipartUploadResponse{o: m.Root()}, nil
}

func NewAbortMultipartUploadResponse() []byte {
	b := zap.NewBuilder(64)
	ob := b.StartObject(abortMultipartUploadResponseSize)
	ob.FinishAsRoot()
	return b.Finish()
}

// --- 14. ListPartsRequest / ListPartsResponse ---

const (
	listPartsRequestBucketOff           = 0
	listPartsRequestKeyOff              = 8
	listPartsRequestUploadIdOff         = 16
	listPartsRequestPartNumberMarkerOff = 24
	listPartsRequestMaxPartsOff         = 28
	listPartsRequestSize                = 32
)

type ListPartsRequest struct{ o zap.Object }

func WrapListPartsRequest(b []byte) (ListPartsRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return ListPartsRequest{}, err
	}
	return ListPartsRequest{o: m.Root()}, nil
}

func (t ListPartsRequest) Bucket() string   { return t.o.Text(listPartsRequestBucketOff) }
func (t ListPartsRequest) Key() string      { return t.o.Text(listPartsRequestKeyOff) }
func (t ListPartsRequest) UploadId() string { return t.o.Text(listPartsRequestUploadIdOff) }
func (t ListPartsRequest) PartNumberMarker() uint32 {
	return t.o.Uint32(listPartsRequestPartNumberMarkerOff)
}
func (t ListPartsRequest) MaxParts() uint32 { return t.o.Uint32(listPartsRequestMaxPartsOff) }

type ListPartsRequestInput struct {
	Bucket           string
	Key              string
	UploadId         string
	PartNumberMarker uint32
	MaxParts         uint32
}

func NewListPartsRequest(in ListPartsRequestInput) []byte {
	b := zap.NewBuilder(len(in.Bucket) + len(in.Key) + len(in.UploadId) + 64)
	ob := b.StartObject(listPartsRequestSize)
	ob.SetText(listPartsRequestBucketOff, in.Bucket)
	ob.SetText(listPartsRequestKeyOff, in.Key)
	ob.SetText(listPartsRequestUploadIdOff, in.UploadId)
	ob.SetUint32(listPartsRequestPartNumberMarkerOff, in.PartNumberMarker)
	ob.SetUint32(listPartsRequestMaxPartsOff, in.MaxParts)
	ob.FinishAsRoot()
	return b.Finish()
}

const (
	listPartsResponsePartsOff                = 0
	listPartsResponseIsTruncatedOff          = 8
	listPartsResponseNextPartNumberMarkerOff = 12
	listPartsResponseSize                    = 16
)

type ListPartsResponse struct{ o zap.Object }

func WrapListPartsResponse(b []byte) (ListPartsResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return ListPartsResponse{}, err
	}
	return ListPartsResponse{o: m.Root()}, nil
}

func (t ListPartsResponse) Parts() zap.List   { return t.o.List(listPartsResponsePartsOff) }
func (t ListPartsResponse) IsTruncated() bool { return t.o.Bool(listPartsResponseIsTruncatedOff) }
func (t ListPartsResponse) NextPartNumberMarker() uint32 {
	return t.o.Uint32(listPartsResponseNextPartNumberMarkerOff)
}

type ListPartsResponseInput struct {
	Parts                []PartInfoInput
	IsTruncated          bool
	NextPartNumberMarker uint32
}

func NewListPartsResponse(in ListPartsResponseInput) []byte {
	b := zap.NewBuilder(len(in.Parts)*64 + 64)
	ob := b.StartObject(listPartsResponseSize)
	if len(in.Parts) > 0 {
		lb := b.StartList(0)
		for _, p := range in.Parts {
			lb.AddObjectBytes(NewPartInfo(p))
		}
		ob.SetList(listPartsResponsePartsOff, lb.FinishOffset(), len(in.Parts))
	} else {
		ob.SetList(listPartsResponsePartsOff, 0, 0)
	}
	ob.SetBool(listPartsResponseIsTruncatedOff, in.IsTruncated)
	ob.SetUint32(listPartsResponseNextPartNumberMarkerOff, in.NextPartNumberMarker)
	ob.FinishAsRoot()
	return b.Finish()
}
