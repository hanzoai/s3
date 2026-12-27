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
	n := zap.HeaderSize + authCapabilitySize + len(in.AccessKey) + len(in.SecretKey) + len(in.SessionToken)
	e := initFlatEnc(make([]byte, n), authCapabilitySize)
	e.setText(authCapabilityAccessKeyOff, in.AccessKey)
	e.setText(authCapabilitySecretKeyOff, in.SecretKey)
	e.setText(authCapabilitySessionTokenOff, in.SessionToken)
	return e.finish()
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
	return writeMetadataEntryInto(make([]byte, metadataEntryEncodedSize(in)), in)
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
	return writeBucketInfoInto(make([]byte, bucketInfoEncodedSize(in)), in)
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
	return writeObjectInfoInto(make([]byte, objectInfoEncodedSize(in)), in)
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
	return writeCompletedPartInto(make([]byte, completedPartEncodedSize(in)), in)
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
	return writePartInfoInto(make([]byte, partInfoEncodedSize(in)), in)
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
	return encodeGetObjectRequestInto(make([]byte, getObjectRequestEncodedSize(in)), in)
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
	n := zap.HeaderSize + getObjectResponseSize
	if len(in.Metadata) > 0 {
		n += metadataListPayloadSize(in.Metadata)
	}
	n += len(in.Data) + len(in.ContentType) + len(in.Etag) + len(in.CacheControl)
	e := initFlatEnc(make([]byte, n), getObjectResponseSize)
	e.writeMetadataList(getObjectResponseMetadataOff, in.Metadata)
	e.setBytes(getObjectResponseDataOff, in.Data)
	e.setText(getObjectResponseContentTypeOff, in.ContentType)
	e.setText(getObjectResponseEtagOff, in.Etag)
	e.setText(getObjectResponseCacheControlOff, in.CacheControl)
	e.setInt64(getObjectResponseSizeOff, in.Size)
	e.setInt64(getObjectResponseLastModifiedUnixOff, in.LastModifiedUnix)
	e.setInt64(getObjectResponseLastModifiedUnixNsOff, in.LastModifiedUnixNs)
	e.setInt64(getObjectResponseContentRangeStartOff, in.ContentRangeStart)
	e.setInt64(getObjectResponseContentRangeEndOff, in.ContentRangeEnd)
	e.setBool(getObjectResponseIsPartialOff, in.IsPartial)
	return e.finish()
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
	return encodePutObjectRequestInto(make([]byte, putObjectRequestEncodedSize(in)), in)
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
	n := zap.HeaderSize + putObjectResponseSize + len(in.Etag)
	e := initFlatEnc(make([]byte, n), putObjectResponseSize)
	e.setText(putObjectResponseEtagOff, in.Etag)
	e.setInt64(putObjectResponseSizeOff, in.Size)
	e.setInt64(putObjectResponseLastModifiedUnixOff, in.LastModifiedUnix)
	e.setInt64(putObjectResponseLastModifiedUnixNsOff, in.LastModifiedUnixNs)
	return e.finish()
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
	return encodeBucketExistsRequestInto(make([]byte, bucketExistsRequestEncodedSize(in)), in)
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
	e := initFlatEnc(make([]byte, zap.HeaderSize+bucketExistsResponseSize), bucketExistsResponseSize)
	e.setBool(bucketExistsResponseExistsOff, in.Exists)
	return e.finish()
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
	n := zap.HeaderSize + makeBucketRequestSize + len(in.Bucket) + len(in.Region)
	e := initFlatEnc(make([]byte, n), makeBucketRequestSize)
	e.setText(makeBucketRequestBucketOff, in.Bucket)
	e.setText(makeBucketRequestRegionOff, in.Region)
	return e.finish()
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
	e := initFlatEnc(make([]byte, zap.HeaderSize+makeBucketResponseSize), makeBucketResponseSize)
	e.setBool(makeBucketResponseCreatedOff, in.Created)
	return e.finish()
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
	e := initFlatEnc(make([]byte, zap.HeaderSize+listBucketsRequestSize), listBucketsRequestSize)
	return e.finish()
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
	n := zap.HeaderSize + listBucketsResponseSize
	for i := range in.Buckets {
		n += 4 + bucketInfoEncodedSize(in.Buckets[i])
	}
	e := initFlatEnc(make([]byte, n), listBucketsResponseSize)
	if len(in.Buckets) > 0 {
		e.startList(listBucketsResponseBucketsOff, len(in.Buckets))
		for i := range in.Buckets {
			sz := bucketInfoEncodedSize(in.Buckets[i])
			writeBucketInfoInto(e.appendRawListElem(sz), in.Buckets[i])
		}
	}
	return e.finish()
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
	n := zap.HeaderSize + removeBucketRequestSize + len(in.Bucket)
	e := initFlatEnc(make([]byte, n), removeBucketRequestSize)
	e.setText(removeBucketRequestBucketOff, in.Bucket)
	e.setBool(removeBucketRequestForceOff, in.Force)
	return e.finish()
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
	e := initFlatEnc(make([]byte, zap.HeaderSize+removeBucketResponseSize), removeBucketResponseSize)
	return e.finish()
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
	return encodeStatObjectRequestInto(make([]byte, statObjectRequestEncodedSize(in)), in)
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
	return writeObjectInfoInto(make([]byte, objectInfoEncodedSize(in)), in)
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
	return encodeDeleteObjectRequestInto(make([]byte, deleteObjectRequestEncodedSize(in)), in)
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
	e := initFlatEnc(make([]byte, zap.HeaderSize+deleteObjectResponseSize), deleteObjectResponseSize)
	e.setBool(deleteObjectResponseDeletedOff, in.Deleted)
	return e.finish()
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
	return encodeListObjectsRequestInto(make([]byte, listObjectsRequestEncodedSize(in)), in)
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
	n := zap.HeaderSize + listObjectsResponseSize
	if len(in.Objects) > 0 {
		for i := range in.Objects {
			n += 4 + objectInfoEncodedSize(in.Objects[i])
		}
	}
	if len(in.CommonPrefixes) > 0 {
		n = align8(n)
		for _, cp := range in.CommonPrefixes {
			n += 4 + len(cp)
		}
	}
	n += len(in.NextMarker)
	e := initFlatEnc(make([]byte, n), listObjectsResponseSize)
	if len(in.Objects) > 0 {
		e.startList(listObjectsResponseObjectsOff, len(in.Objects))
		for i := range in.Objects {
			sz := objectInfoEncodedSize(in.Objects[i])
			writeObjectInfoInto(e.appendRawListElem(sz), in.Objects[i])
		}
	}
	if len(in.CommonPrefixes) > 0 {
		e.startList(listObjectsResponseCommonPrefixesOff, len(in.CommonPrefixes))
		for _, cp := range in.CommonPrefixes {
			copy(e.appendRawListElem(len(cp)), cp)
		}
	}
	e.setText(listObjectsResponseNextMarkerOff, in.NextMarker)
	e.setBool(listObjectsResponseIsTruncatedOff, in.IsTruncated)
	return e.finish()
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
	n := zap.HeaderSize + createMultipartUploadRequestSize
	if len(in.Metadata) > 0 {
		n += metadataListPayloadSize(in.Metadata)
	}
	n += len(in.Bucket) + len(in.Key) + len(in.ContentType) + len(in.CacheControl)
	e := initFlatEnc(make([]byte, n), createMultipartUploadRequestSize)
	e.writeMetadataList(createMultipartUploadRequestMetadataOff, in.Metadata)
	e.setText(createMultipartUploadRequestBucketOff, in.Bucket)
	e.setText(createMultipartUploadRequestKeyOff, in.Key)
	e.setText(createMultipartUploadRequestContentTypeOff, in.ContentType)
	e.setText(createMultipartUploadRequestCacheControlOff, in.CacheControl)
	return e.finish()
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
	n := zap.HeaderSize + createMultipartUploadResponseSize + len(in.UploadId)
	e := initFlatEnc(make([]byte, n), createMultipartUploadResponseSize)
	e.setText(createMultipartUploadResponseUploadIdOff, in.UploadId)
	return e.finish()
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
	return encodeUploadPartRequestInto(make([]byte, uploadPartRequestEncodedSize(in)), in)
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
	n := zap.HeaderSize + uploadPartResponseSize + len(in.Etag)
	e := initFlatEnc(make([]byte, n), uploadPartResponseSize)
	e.setText(uploadPartResponseEtagOff, in.Etag)
	e.setInt64(uploadPartResponseSizeOff, in.Size)
	return e.finish()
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
	n := zap.HeaderSize + completeMultipartUploadRequestSize
	for i := range in.Parts {
		n += 4 + completedPartEncodedSize(in.Parts[i])
	}
	n += len(in.Bucket) + len(in.Key) + len(in.UploadId)
	e := initFlatEnc(make([]byte, n), completeMultipartUploadRequestSize)
	if len(in.Parts) > 0 {
		e.startList(completeMultipartUploadRequestPartsOff, len(in.Parts))
		for i := range in.Parts {
			sz := completedPartEncodedSize(in.Parts[i])
			writeCompletedPartInto(e.appendRawListElem(sz), in.Parts[i])
		}
	}
	e.setText(completeMultipartUploadRequestBucketOff, in.Bucket)
	e.setText(completeMultipartUploadRequestKeyOff, in.Key)
	e.setText(completeMultipartUploadRequestUploadIdOff, in.UploadId)
	return e.finish()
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
	n := zap.HeaderSize + completeMultipartUploadResponseSize + len(in.Etag)
	e := initFlatEnc(make([]byte, n), completeMultipartUploadResponseSize)
	e.setText(completeMultipartUploadResponseEtagOff, in.Etag)
	e.setInt64(completeMultipartUploadResponseSizeOff, in.Size)
	e.setInt64(completeMultipartUploadResponseLastModifiedUnixOff, in.LastModifiedUnix)
	e.setInt64(completeMultipartUploadResponseLastModifiedUnixNsOff, in.LastModifiedUnixNs)
	return e.finish()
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
	n := zap.HeaderSize + abortMultipartUploadRequestSize + len(in.Bucket) + len(in.Key) + len(in.UploadId)
	e := initFlatEnc(make([]byte, n), abortMultipartUploadRequestSize)
	e.setText(abortMultipartUploadRequestBucketOff, in.Bucket)
	e.setText(abortMultipartUploadRequestKeyOff, in.Key)
	e.setText(abortMultipartUploadRequestUploadIdOff, in.UploadId)
	return e.finish()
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
	e := initFlatEnc(make([]byte, zap.HeaderSize+abortMultipartUploadResponseSize), abortMultipartUploadResponseSize)
	return e.finish()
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
	n := zap.HeaderSize + listPartsRequestSize + len(in.Bucket) + len(in.Key) + len(in.UploadId)
	e := initFlatEnc(make([]byte, n), listPartsRequestSize)
	e.setText(listPartsRequestBucketOff, in.Bucket)
	e.setText(listPartsRequestKeyOff, in.Key)
	e.setText(listPartsRequestUploadIdOff, in.UploadId)
	e.setUint32(listPartsRequestPartNumberMarkerOff, in.PartNumberMarker)
	e.setUint32(listPartsRequestMaxPartsOff, in.MaxParts)
	return e.finish()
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
	n := zap.HeaderSize + listPartsResponseSize
	for i := range in.Parts {
		n += 4 + partInfoEncodedSize(in.Parts[i])
	}
	e := initFlatEnc(make([]byte, n), listPartsResponseSize)
	if len(in.Parts) > 0 {
		e.startList(listPartsResponsePartsOff, len(in.Parts))
		for i := range in.Parts {
			sz := partInfoEncodedSize(in.Parts[i])
			writePartInfoInto(e.appendRawListElem(sz), in.Parts[i])
		}
	}
	e.setBool(listPartsResponseIsTruncatedOff, in.IsTruncated)
	e.setUint32(listPartsResponseNextPartNumberMarkerOff, in.NextPartNumberMarker)
	return e.finish()
}
