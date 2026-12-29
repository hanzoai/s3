// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.
//
// Package object is S3's native ZAP service — the interface internal Hanzo
// services (hanzo-cloud, team-go, commerce, ...) use to talk to S3 over the
// mesh (zero-copy ZAP over Pure-PQ mTLS, never HTTP). External HTTPS S3 (:9000)
// stays for outside S3 clients; in-cloud callers use :18901 with full parity.
package object

import (
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math"
	"net"
	"sort"
	"strings"
	"time"

	"hanzo.ai/s3/s3/s3api/s3_constants"
	objectwire "hanzo.ai/s3/s3/wire/object"
	zap "zap-proto.io/go"
	"zap-proto.io/go/transport"
)

// Action names matching s3/s3api/s3_constants for per-bucket IAM authorization.
const (
	ActionRead         = s3_constants.ACTION_READ
	ActionWrite        = s3_constants.ACTION_WRITE
	ActionList         = s3_constants.ACTION_LIST
	ActionAdmin        = s3_constants.ACTION_ADMIN
	ActionDeleteBucket = s3_constants.ACTION_DELETE_BUCKET
)

// Credentials holds S3 AccessKey / SecretKey / optional SessionToken carried in
// rpc.Call.Cap on every ZAP RPC.
type Credentials struct {
	AccessKey    string
	SecretKey    string
	SessionToken string
}

// Authorizer enforces S3/IAM authorization on every ZAP RPC before the store is
// invoked. A nil Authorizer allows all authenticated mTLS peers (loopback/test
// or open cluster mode).
type Authorizer interface {
	Authorize(ctx context.Context, creds Credentials, action, bucket, key string) error
}

// BucketFilter may optionally be implemented by an Authorizer to filter the
// results of ListBuckets to only the buckets visible to creds (matching s3api).
type BucketFilter interface {
	CanListBucket(ctx context.Context, creds Credentials, bucket string) bool
}

// AuthorizerFunc adapts a plain function into an Authorizer.
type AuthorizerFunc func(ctx context.Context, creds Credentials, action, bucket, key string) error

func (f AuthorizerFunc) Authorize(ctx context.Context, creds Credentials, action, bucket, key string) error {
	return f(ctx, creds, action, bucket, key)
}

// BucketInfo describes one S3 bucket.
type BucketInfo struct {
	Name         string
	CreationDate time.Time
}

// ObjectInfo describes one S3 object's metadata.
type ObjectInfo struct {
	Key          string
	Size         int64
	ETag         string
	ContentType  string
	CacheControl string
	Metadata     map[string]string
	LastModified time.Time
}

// GetOptions configures a GetObject call.
type GetOptions struct {
	// HasRange requests a byte range. RangeStart is 0-based inclusive.
	// RangeEnd is inclusive when >= RangeStart, or < 0 for read-to-end.
	// When RangeStart < 0 and RangeEnd > 0, it requests the last RangeEnd bytes.
	HasRange    bool
	RangeStart  int64
	RangeEnd    int64
	IfMatch     string
	IfNoneMatch string
	// HasMaxBytes enforces an upper bound on the full object size before
	// reading payload bytes; objects larger than MaxBytes fail with ErrTooLarge.
	HasMaxBytes bool
	MaxBytes    int64
	// ExactRange rejects byte ranges whose RangeEnd >= object size with
	// ErrInvalidRange instead of clamping to EOF.
	ExactRange bool
}

// GetResult is the response of GetObject.
type GetResult struct {
	ObjectInfo
	Data              []byte
	IsPartial         bool
	ContentRangeStart int64
	ContentRangeEnd   int64
}

// PutOptions configures PutObject and CreateMultipartUpload.
type PutOptions struct {
	ContentType  string
	CacheControl string
	Metadata     map[string]string
	// IfMatch requires the current object's ETag to equal this value.
	IfMatch string
	// IfNoneMatch ("*" or an ETag) rejects the write when the condition holds.
	IfNoneMatch string
}

// PutResult is returned by PutObject and CompleteMultipartUpload.
type PutResult struct {
	ETag         string
	Size         int64
	LastModified time.Time
}

// ListOptions configures ListObjects.
type ListOptions struct {
	Prefix    string
	Delimiter string
	Marker    string
	MaxKeys   uint32
}

// ListResult is returned by ListObjects.
type ListResult struct {
	Objects        []ObjectInfo
	CommonPrefixes []string
	NextMarker     string
	IsTruncated    bool
}

// CompletedPart identifies one uploaded part during CompleteMultipartUpload.
type CompletedPart struct {
	PartNumber uint32
	ETag       string
}

// PartInfo describes an uploaded multipart part.
type PartInfo struct {
	PartNumber   uint32
	ETag         string
	Size         int64
	LastModified time.Time
}

// ListPartsResult is returned by ListParts.
type ListPartsResult struct {
	Parts                []PartInfo
	IsTruncated          bool
	NextPartNumberMarker uint32
}

// ObjectStore is the backend the ZAP service delegates to. FilerStore backs it
// with the real Hanzo S3 filer + chunked volume servers; tests may also supply
// an in-memory store.
type ObjectStore interface {
	BucketExists(ctx context.Context, bucket string) (bool, error)
	MakeBucket(ctx context.Context, bucket, region string) error
	ListBuckets(ctx context.Context) ([]BucketInfo, error)
	RemoveBucket(ctx context.Context, bucket string, force bool) error
	Stat(ctx context.Context, bucket, key string) (ObjectInfo, error)
	Get(ctx context.Context, bucket, key string, opts GetOptions) (GetResult, error)
	Put(ctx context.Context, bucket, key string, data []byte, opts PutOptions) (PutResult, error)
	Delete(ctx context.Context, bucket, key string) (bool, error)
	List(ctx context.Context, bucket string, opts ListOptions) (ListResult, error)
	CreateMultipartUpload(ctx context.Context, bucket, key string, opts PutOptions) (string, error)
	UploadPart(ctx context.Context, bucket, key, uploadID string, partNumber uint32, data []byte) (PartInfo, error)
	CompleteMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []CompletedPart) (PutResult, error)
	AbortMultipartUpload(ctx context.Context, bucket, key, uploadID string) error
	ListParts(ctx context.Context, bucket, key, uploadID string, marker, maxParts uint32) (ListPartsResult, error)
}

// MultipartCreateStore is an optional capability. Implementations must test
// absence and publish the completed object in one authoritative transaction.
type MultipartCreateStore interface {
	CompleteMultipartUploadIfAbsent(ctx context.Context, bucket, key, uploadID string, parts []CompletedPart) (PutResult, error)
}

// ServerOption configures the ZAP object service dispatcher.
type ServerOption func(*serverConfig)

type serverConfig struct {
	authorizer Authorizer
}

// WithAuthorizer attaches an S3/IAM Authorizer evaluated on every RPC.
func WithAuthorizer(a Authorizer) ServerOption {
	return func(c *serverConfig) { c.authorizer = a }
}

// handler adapts an ObjectStore + optional Authorizer to the generated
// HanzoS3ObjectHandler contract.
type handler struct {
	store ObjectStore
	auth  Authorizer
}

func decodeCredentials(capBytes []byte) (Credentials, error) {
	if len(capBytes) == 0 {
		return Credentials{}, nil
	}
	v, err := objectwire.WrapAuthCapability(capBytes)
	if err != nil {
		return Credentials{}, Errorf(ErrAccessDenied, "malformed auth capability: %v", err)
	}
	return Credentials{
		AccessKey:    v.AccessKey(),
		SecretKey:    v.SecretKey(),
		SessionToken: v.SessionToken(),
	}, nil
}

func (h handler) authorize(ctx context.Context, capBytes []byte, action, bucket, key string) (Credentials, error) {
	creds, err := decodeCredentials(capBytes)
	if err != nil {
		return Credentials{}, err
	}
	if h.auth == nil {
		return creds, nil
	}
	if err := h.auth.Authorize(ctx, creds, action, bucket, key); err != nil {
		if ErrorCode(err) != "" {
			return creds, err
		}
		return creds, Errorf(ErrAccessDenied, "%v", err)
	}
	return creds, nil
}

func metaToWire(m map[string]string) []objectwire.MetadataEntryInput {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]objectwire.MetadataEntryInput, 0, len(keys))
	for _, k := range keys {
		out = append(out, objectwire.MetadataEntryInput{Key: k, Value: m[k]})
	}
	return out
}

func readMetaList(ml zap.List) map[string]string {
	n := ml.Length()
	if n == 0 {
		return nil
	}
	out := make(map[string]string, n)
	ml.Each(func(_ int, elem zap.Object) bool {
		e := objectwire.MetadataEntryFromObject(elem)
		k := strings.ToLower(strings.TrimSpace(e.Key()))
		if k != "" {
			out[strings.Clone(k)] = strings.Clone(e.Value())
		}
		return true
	})
	return out
}

func modUnixAndNs(t time.Time) (int64, int64) {
	if t.IsZero() {
		return 0, 0
	}
	return t.Unix(), t.UnixNano()
}

func timeFromUnixAndNs(sec, ns int64) time.Time {
	if ns > 0 {
		return time.Unix(0, ns).UTC()
	}
	if sec > 0 {
		return time.Unix(sec, 0).UTC()
	}
	return time.Time{}
}

func objectInfoToWire(in ObjectInfo) objectwire.ObjectInfoInput {
	mod, modNs := modUnixAndNs(in.LastModified)
	return objectwire.ObjectInfoInput{
		Key:                in.Key,
		Etag:               in.ETag,
		ContentType:        in.ContentType,
		CacheControl:       in.CacheControl,
		Size:               in.Size,
		LastModifiedUnix:   mod,
		LastModifiedUnixNs: modNs,
		Metadata:           metaToWire(in.Metadata),
	}
}

func (h handler) GetObject(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapGetObjectRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode GetObjectRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionRead, v.Bucket(), v.Key()); err != nil {
		return nil, err
	}
	res, err := h.store.Get(ctx, v.Bucket(), v.Key(), GetOptions{
		HasRange:    v.HasRange(),
		RangeStart:  v.RangeStart(),
		RangeEnd:    v.RangeEnd(),
		IfMatch:     v.IfMatch(),
		IfNoneMatch: v.IfNoneMatch(),
		HasMaxBytes: v.HasMaxBytes(),
		MaxBytes:    v.MaxBytes(),
		ExactRange:  v.ExactRange(),
	})
	if err != nil {
		return nil, err
	}
	mod, modNs := modUnixAndNs(res.LastModified)
	return objectwire.NewGetObjectResponse(objectwire.GetObjectResponseInput{
		Data:               res.Data,
		ContentType:        res.ContentType,
		Etag:               res.ETag,
		CacheControl:       res.CacheControl,
		Size:               res.Size,
		LastModifiedUnix:   mod,
		LastModifiedUnixNs: modNs,
		Metadata:           metaToWire(res.Metadata),
		ContentRangeStart:  res.ContentRangeStart,
		ContentRangeEnd:    res.ContentRangeEnd,
		IsPartial:          res.IsPartial,
	}), nil
}

func (h handler) PutObject(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapPutObjectRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode PutObjectRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionWrite, v.Bucket(), v.Key()); err != nil {
		return nil, err
	}
	data := v.Data()
	ifMatch := v.IfMatch()
	ifNoneMatch := v.IfNoneMatch()
	if (ifMatch != "" || ifNoneMatch != "") && int64(len(data)) > objectwire.MaxSinglePutBytes {
		return nil, Errorf(ErrTooLarge, "conditional put of %d bytes exceeds single-request limit %d", len(data), objectwire.MaxSinglePutBytes)
	}
	meta := readMetaList(v.Metadata())
	res, err := h.store.Put(ctx, strings.Clone(v.Bucket()), strings.Clone(v.Key()), data, PutOptions{
		ContentType:  strings.Clone(v.ContentType()),
		CacheControl: strings.Clone(v.CacheControl()),
		Metadata:     meta,
		IfMatch:      ifMatch,
		IfNoneMatch:  ifNoneMatch,
	})
	if err != nil {
		return nil, err
	}
	mod, modNs := modUnixAndNs(res.LastModified)
	return objectwire.NewPutObjectResponse(objectwire.PutObjectResponseInput{
		Etag:               res.ETag,
		Size:               res.Size,
		LastModifiedUnix:   mod,
		LastModifiedUnixNs: modNs,
	}), nil
}

func (h handler) BucketExists(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapBucketExistsRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode BucketExistsRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionRead, v.Bucket(), ""); err != nil {
		return nil, err
	}
	exists, err := h.store.BucketExists(ctx, v.Bucket())
	if err != nil {
		return nil, err
	}
	return objectwire.NewBucketExistsResponse(objectwire.BucketExistsResponseInput{Exists: exists}), nil
}

func (h handler) MakeBucket(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapMakeBucketRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode MakeBucketRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionAdmin, v.Bucket(), ""); err != nil {
		return nil, err
	}
	if err := h.store.MakeBucket(ctx, strings.Clone(v.Bucket()), strings.Clone(v.Region())); err != nil {
		return nil, err
	}
	return objectwire.NewMakeBucketResponse(objectwire.MakeBucketResponseInput{Created: true}), nil
}

func (h handler) ListBuckets(capBytes, req []byte) ([]byte, error) {
	if _, err := objectwire.WrapListBucketsRequest(req); err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode ListBucketsRequest: %v", err)
	}
	ctx := context.Background()
	creds, err := h.authorize(ctx, capBytes, ActionList, "", "")
	if err != nil {
		return nil, err
	}
	buckets, err := h.store.ListBuckets(ctx)
	if err != nil {
		return nil, err
	}
	filter, hasFilter := h.auth.(BucketFilter)
	out := make([]objectwire.BucketInfoInput, 0, len(buckets))
	for _, b := range buckets {
		if hasFilter && !filter.CanListBucket(ctx, creds, b.Name) {
			continue
		}
		var ts int64
		if !b.CreationDate.IsZero() {
			ts = b.CreationDate.Unix()
		}
		out = append(out, objectwire.BucketInfoInput{Name: b.Name, CreationDateUnix: ts})
	}
	return objectwire.NewListBucketsResponse(objectwire.ListBucketsResponseInput{Buckets: out}), nil
}

func (h handler) RemoveBucket(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapRemoveBucketRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode RemoveBucketRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionDeleteBucket, v.Bucket(), ""); err != nil {
		return nil, err
	}
	if err := h.store.RemoveBucket(ctx, v.Bucket(), v.Force()); err != nil {
		return nil, err
	}
	return objectwire.NewRemoveBucketResponse(), nil
}

func (h handler) StatObject(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapStatObjectRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode StatObjectRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionRead, v.Bucket(), v.Key()); err != nil {
		return nil, err
	}
	info, err := h.store.Stat(ctx, v.Bucket(), v.Key())
	if err != nil {
		return nil, err
	}
	return objectwire.NewStatObjectResponse(objectInfoToWire(info)), nil
}

func (h handler) DeleteObject(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapDeleteObjectRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode DeleteObjectRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionWrite, v.Bucket(), v.Key()); err != nil {
		return nil, err
	}
	deleted, err := h.store.Delete(ctx, v.Bucket(), v.Key())
	if err != nil {
		return nil, err
	}
	return objectwire.NewDeleteObjectResponse(objectwire.DeleteObjectResponseInput{Deleted: deleted}), nil
}

func (h handler) ListObjects(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapListObjectsRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode ListObjectsRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionList, v.Bucket(), v.Prefix()); err != nil {
		return nil, err
	}
	res, err := h.store.List(ctx, v.Bucket(), ListOptions{
		Prefix:    v.Prefix(),
		Delimiter: v.Delimiter(),
		Marker:    v.Marker(),
		MaxKeys:   v.MaxKeys(),
	})
	if err != nil {
		return nil, err
	}
	objs := make([]objectwire.ObjectInfoInput, 0, len(res.Objects))
	for _, o := range res.Objects {
		objs = append(objs, objectInfoToWire(o))
	}
	return objectwire.NewListObjectsResponse(objectwire.ListObjectsResponseInput{
		Objects:        objs,
		CommonPrefixes: res.CommonPrefixes,
		NextMarker:     res.NextMarker,
		IsTruncated:    res.IsTruncated,
	}), nil
}

func (h handler) CreateMultipartUpload(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapCreateMultipartUploadRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode CreateMultipartUploadRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionWrite, v.Bucket(), v.Key()); err != nil {
		return nil, err
	}
	meta := readMetaList(v.Metadata())
	id, err := h.store.CreateMultipartUpload(ctx, strings.Clone(v.Bucket()), strings.Clone(v.Key()), PutOptions{
		ContentType:  strings.Clone(v.ContentType()),
		CacheControl: strings.Clone(v.CacheControl()),
		Metadata:     meta,
	})
	if err != nil {
		return nil, err
	}
	return objectwire.NewCreateMultipartUploadResponse(objectwire.CreateMultipartUploadResponseInput{UploadId: id}), nil
}

func (h handler) UploadPart(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapUploadPartRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode UploadPartRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionWrite, v.Bucket(), v.Key()); err != nil {
		return nil, err
	}
	info, err := h.store.UploadPart(ctx, v.Bucket(), v.Key(), v.UploadId(), v.PartNumber(), v.Data())
	if err != nil {
		return nil, err
	}
	return objectwire.NewUploadPartResponse(objectwire.UploadPartResponseInput{
		Etag: info.ETag,
		Size: info.Size,
	}), nil
}

func (h handler) CompleteMultipartUpload(capBytes, req []byte) ([]byte, error) {
	return h.completeMultipartUpload(capBytes, req, false)
}

func (h handler) CompleteMultipartUploadIfAbsent(capBytes, req []byte) ([]byte, error) {
	return h.completeMultipartUpload(capBytes, req, true)
}

func (h handler) completeMultipartUpload(capBytes, req []byte, ifAbsent bool) ([]byte, error) {
	v, err := objectwire.WrapCompleteMultipartUploadRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode CompleteMultipartUploadRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionWrite, v.Bucket(), v.Key()); err != nil {
		return nil, err
	}
	complete := h.store.CompleteMultipartUpload
	if ifAbsent {
		creator, ok := h.store.(MultipartCreateStore)
		if !ok {
			return nil, Errorf(ErrNotImplemented, "atomic multipart create unavailable")
		}
		complete = creator.CompleteMultipartUploadIfAbsent
	}
	pl := v.Parts()
	parts := make([]CompletedPart, 0, pl.Length())
	pl.Each(func(_ int, elem zap.Object) bool {
		p := objectwire.CompletedPartFromObject(elem)
		parts = append(parts, CompletedPart{PartNumber: p.PartNumber(), ETag: p.Etag()})
		return true
	})
	res, err := complete(ctx, v.Bucket(), v.Key(), v.UploadId(), parts)
	if err != nil {
		return nil, err
	}
	mod, modNs := modUnixAndNs(res.LastModified)
	return objectwire.NewCompleteMultipartUploadResponse(objectwire.CompleteMultipartUploadResponseInput{
		Etag:               res.ETag,
		Size:               res.Size,
		LastModifiedUnix:   mod,
		LastModifiedUnixNs: modNs,
	}), nil
}

func (h handler) AbortMultipartUpload(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapAbortMultipartUploadRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode AbortMultipartUploadRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionWrite, v.Bucket(), v.Key()); err != nil {
		return nil, err
	}
	if err := h.store.AbortMultipartUpload(ctx, v.Bucket(), v.Key(), v.UploadId()); err != nil {
		return nil, err
	}
	return objectwire.NewAbortMultipartUploadResponse(), nil
}

func (h handler) ListParts(capBytes, req []byte) ([]byte, error) {
	v, err := objectwire.WrapListPartsRequest(req)
	if err != nil {
		return nil, Errorf(ErrInvalidArgument, "decode ListPartsRequest: %v", err)
	}
	ctx := context.Background()
	if _, err := h.authorize(ctx, capBytes, ActionRead, v.Bucket(), v.Key()); err != nil {
		return nil, err
	}
	res, err := h.store.ListParts(ctx, v.Bucket(), v.Key(), v.UploadId(), v.PartNumberMarker(), v.MaxParts())
	if err != nil {
		return nil, err
	}
	parts := make([]objectwire.PartInfoInput, 0, len(res.Parts))
	for _, p := range res.Parts {
		var mod int64
		if !p.LastModified.IsZero() {
			mod = p.LastModified.Unix()
		}
		parts = append(parts, objectwire.PartInfoInput{
			PartNumber:       p.PartNumber,
			Etag:             p.ETag,
			Size:             p.Size,
			LastModifiedUnix: mod,
		})
	}
	return objectwire.NewListPartsResponse(objectwire.ListPartsResponseInput{
		Parts:                parts,
		IsTruncated:          res.IsTruncated,
		NextPartNumberMarker: res.NextPartNumberMarker,
	}), nil
}

// Dispatch returns the HanzoS3Object server dispatch bound to store.
func Dispatch(store ObjectStore, opts ...ServerOption) transport.Dispatch {
	h := newHandler(store, opts...)
	return func(envelope []byte) ([]byte, error) {
		return objectwire.DispatchHanzoS3Object(h, envelope)
	}
}

// CallHandler returns a zero-copy transport.CallHandler bound to store.
func CallHandler(store ObjectStore, opts ...ServerOption) transport.CallHandler {
	return objectwire.CallHandlerHanzoS3Object(newHandler(store, opts...))
}

func newHandler(store ObjectStore, opts ...ServerOption) handler {
	var cfg serverConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return handler{store: store, auth: cfg.authorizer}
}

func strictMLDSACertAllowed(cert *x509.Certificate, isCA bool) bool {
	if cert == nil || cert.IsCA != isCA || (cert.SignatureAlgorithm != x509.MLDSA65 && cert.SignatureAlgorithm != x509.MLDSA87) {
		return false
	}
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	return ok && pub != nil && (pub.Parameters() == mldsa.MLDSA65() || (isCA && pub.Parameters() == mldsa.MLDSA87()))
}

func verifyStrictPeerMLDSA(st tls.ConnectionState) error {
	if st.DidResume || len(st.VerifiedChains) == 0 || len(st.PeerCertificates) == 0 {
		return fmt.Errorf("%w: fresh verified ML-DSA-65 mTLS peer identity required", transport.ErrPurePQRequired)
	}
	for i, cert := range st.PeerCertificates {
		if !strictMLDSACertAllowed(cert, i > 0) {
			return fmt.Errorf("%w: peer cert[%d] must be ML-DSA-65 leaf / ML-DSA-65/87 issuer", transport.ErrPurePQRequired, i)
		}
	}
	for ci, chain := range st.VerifiedChains {
		for i, cert := range chain {
			if !strictMLDSACertAllowed(cert, i > 0) {
				return fmt.Errorf("%w: verified chain[%d][%d] must be ML-DSA-65 leaf / ML-DSA-65/87 issuer", transport.ErrPurePQRequired, ci, i)
			}
		}
	}
	return nil
}

// validatePurePQServerConfig fails closed unless conf carries FIPS 204 ML-DSA-65
// server credentials and a client CA pool for mutual authentication.
func validatePurePQServerConfig(conf *tls.Config) (*tls.Config, error) {
	if conf == nil {
		return nil, fmt.Errorf("%w: nil server TLS config", transport.ErrPurePQRequired)
	}
	if len(conf.Certificates) == 0 && conf.GetCertificate == nil {
		return nil, fmt.Errorf("%w: server certificate required", transport.ErrPurePQRequired)
	}
	for i, cert := range conf.Certificates {
		if err := validateMLDSACert(cert, fmt.Sprintf("server cert[%d]", i)); err != nil {
			return nil, err
		}
	}
	if conf.ClientCAs == nil {
		return nil, fmt.Errorf("%w: ClientCAs required for mutual Pure-PQ mTLS (fail-closed)", transport.ErrPurePQRequired)
	}
	cloned := conf.Clone()
	cloned.MinVersion = tls.VersionTLS13
	cloned.MaxVersion = tls.VersionTLS13
	cloned.SessionTicketsDisabled = true
	cloned.InsecureSkipVerify = false
	cloned.ClientAuth = tls.RequireAndVerifyClientCert
	prev := cloned.VerifyConnection
	cloned.VerifyConnection = func(st tls.ConnectionState) error {
		if err := verifyStrictPeerMLDSA(st); err != nil {
			return err
		}
		if prev != nil {
			return prev(st)
		}
		return nil
	}
	return cloned, nil
}

func validatePurePQClientConfig(conf *tls.Config) (*tls.Config, error) {
	if conf == nil {
		return nil, fmt.Errorf("%w: nil client TLS config", transport.ErrPurePQRequired)
	}
	if conf.RootCAs == nil {
		return nil, fmt.Errorf("%w: RootCAs required for Pure-PQ mTLS client (fail-closed)", transport.ErrPurePQRequired)
	}
	if len(conf.Certificates) == 0 && conf.GetClientCertificate == nil {
		return nil, fmt.Errorf("%w: client ML-DSA-65 certificate required for Pure-PQ mTLS", transport.ErrPurePQRequired)
	}
	for i, cert := range conf.Certificates {
		if err := validateMLDSACert(cert, fmt.Sprintf("client cert[%d]", i)); err != nil {
			return nil, err
		}
	}
	cloned := conf.Clone()
	cloned.MinVersion = tls.VersionTLS13
	cloned.MaxVersion = tls.VersionTLS13
	cloned.SessionTicketsDisabled = true
	cloned.InsecureSkipVerify = false
	prev := cloned.VerifyConnection
	cloned.VerifyConnection = func(st tls.ConnectionState) error {
		if err := verifyStrictPeerMLDSA(st); err != nil {
			return err
		}
		if prev != nil {
			return prev(st)
		}
		return nil
	}
	return cloned, nil
}

func validateMLDSACert(cert tls.Certificate, label string) error {
	if len(cert.Certificate) == 0 {
		if cert.Leaf != nil {
			if !strictMLDSACertAllowed(cert.Leaf, false) {
				return fmt.Errorf("%w: %s uses %v/%v, want FIPS 204 ML-DSA-65", transport.ErrPurePQRequired, label, cert.Leaf.PublicKeyAlgorithm, cert.Leaf.SignatureAlgorithm)
			}
			return nil
		}
		return fmt.Errorf("%w: %s is empty", transport.ErrPurePQRequired, label)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("%w: parse %s[%d]: %v", transport.ErrPurePQRequired, label, i, err)
		}
		if !strictMLDSACertAllowed(parsed, i > 0) {
			return fmt.Errorf("%w: %s[%d] uses %v/%v, want FIPS 204 ML-DSA-65 leaf / ML-DSA-65/87 issuer", transport.ErrPurePQRequired, label, i, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
		}
	}
	return nil
}

// ServePurePQ starts the native ZAP S3 service over fail-closed 100% Pure-PQ
// mTLS (TLS 1.3 + MLKEM1024 + FIPS 204 ML-DSA-65 certificates, mutual client-cert
// verification required; classical P-256/RSA/ECDSA/hybrid peers and curves are rejected).
func ServePurePQ(network, addr string, store ObjectStore, conf *tls.Config, opts ...ServerOption) (*transport.Server, error) {
	checked, err := validatePurePQServerConfig(conf)
	if err != nil {
		return nil, err
	}
	return transport.ListenCallPurePQ(network, addr, checked, CallHandler(store, opts...))
}

// ServeTLS delegates unconditionally to ServePurePQ (TLS 1.3 + MLKEM1024 + ML-DSA-65 mTLS).
func ServeTLS(network, addr string, store ObjectStore, conf *tls.Config, opts ...ServerOption) (*transport.Server, error) {
	return ServePurePQ(network, addr, store, conf, opts...)
}

// Serve starts the native ZAP S3 service over plaintext on network/addr.
// Loopback/test path only; production mesh uses ServePurePQ / ServeTLS.
func Serve(network, addr string, store ObjectStore, opts ...ServerOption) (*transport.Server, error) {
	ln, err := net.Listen(network, addr)
	if err != nil {
		return nil, err
	}
	return transport.ServeCall(ln, CallHandler(store, opts...)), nil
}

// ClientInterface is the typed S3 ZAP client surface that in-cloud drivers
// (including hanzo-cloud internal/driver/s3) consume.
type ClientInterface interface {
	Close() error
	Ready(ctx context.Context) error
	TLSState() *tls.ConnectionState
	VerifyPQ() error
	VerifyPurePQ() error

	BucketExists(bucket string) (bool, error)
	MakeBucket(bucket, region string) error
	ListBuckets() ([]BucketInfo, error)
	RemoveBucket(bucket string, force bool) error

	StatObject(bucket, key string) (ObjectInfo, error)
	GetObject(bucket, key string) (data []byte, contentType, etag string, err error)
	GetObjectWithOptions(bucket, key string, opts GetOptions) (GetResult, error)
	PutObject(bucket, key string, data []byte, contentType string) (etag string, err error)
	PutObjectWithOptions(bucket, key string, data []byte, opts PutOptions) (PutResult, error)
	DeleteObject(bucket, key string) (bool, error)
	ListObjects(bucket string, opts ListOptions) (ListResult, error)

	CreateMultipartUpload(bucket, key string, opts PutOptions) (string, error)
	UploadPart(bucket, key, uploadID string, partNumber uint32, data []byte) (PartInfo, error)
	CompleteMultipartUpload(bucket, key, uploadID string, parts []CompletedPart) (PutResult, error)
	AbortMultipartUpload(bucket, key, uploadID string) error
	ListParts(bucket, key, uploadID string, marker, maxParts uint32) (ListPartsResult, error)
}

var _ ClientInterface = (*Client)(nil)

// defaultClientLanes is the default adaptive striped TCP/TLS lane count for
// ZAP object clients. Single-stream C=1 traffic stays pinned to lane 0 for a
// warm TCP congestion window; concurrent C>=2 traffic stripes across all lanes
// to saturate multi-core AES-GCM and NIC RSS queues with frame coalescing.
const defaultClientLanes = 4

// ClientOption configures a ZAP S3 Client.
type ClientOption func(*clientConfig)

type clientConfig struct {
	cap   []byte
	lanes int
}

// WithLanes sets the number of striped TCP/TLS connection lanes used by
// DialPurePQ, DialTLS, and Dial. Values <= 0 use defaultClientLanes.
func WithLanes(n int) ClientOption {
	return func(c *clientConfig) { c.lanes = n }
}

func resolveClientConfig(opts ...ClientOption) clientConfig {
	cfg := clientConfig{lanes: defaultClientLanes}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.lanes <= 0 {
		cfg.lanes = defaultClientLanes
	}
	return cfg
}

// WithCredentials attaches S3 AccessKey/SecretKey credentials to every RPC via
// rpc.Call.Cap.
func WithCredentials(accessKey, secretKey string) ClientOption {
	return WithSessionCredentials(accessKey, secretKey, "")
}

// WithSessionCredentials attaches S3 AccessKey/SecretKey/SessionToken
// credentials to every RPC via rpc.Call.Cap.
func WithSessionCredentials(accessKey, secretKey, sessionToken string) ClientOption {
	capBytes := objectwire.NewAuthCapability(objectwire.AuthCapabilityInput{
		AccessKey:    accessKey,
		SecretKey:    secretKey,
		SessionToken: sessionToken,
	})
	return func(c *clientConfig) { c.cap = capBytes }
}

// Client is the typed S3 ZAP service client internal services hold.
type Client struct {
	conn transport.Conn
	rpc  *objectwire.HanzoS3ObjectClient
}

func newClientWithConfig(conn transport.Conn, cfg clientConfig) *Client {
	return &Client{conn: conn, rpc: objectwire.NewHanzoS3ObjectClient(conn, cfg.cap)}
}

// DialPurePQ connects to addr over fail-closed Pure-PQ mTLS (TLS 1.3 +
// MLKEM1024 + FIPS 204 ML-DSA-65 certificates) using striped multi-lane
// connections and verifies the negotiated state.
func DialPurePQ(network, addr string, conf *tls.Config, opts ...ClientOption) (*Client, error) {
	checked, err := validatePurePQClientConfig(conf)
	if err != nil {
		return nil, err
	}
	cfg := resolveClientConfig(opts...)
	pqConf := transport.PurePQTLSConfig(checked)
	conn, err := dialAdaptiveStriped(cfg.lanes, func() (transport.Conn, error) {
		return transport.DialPurePQ(network, addr, pqConf)
	})
	if err != nil {
		return nil, err
	}
	if err := transport.VerifyPurePQTLSState(conn.TLS()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return newClientWithConfig(conn, cfg), nil
}

// DialTLS delegates unconditionally to DialPurePQ (TLS 1.3 + MLKEM1024 + ML-DSA-65 mTLS).
func DialTLS(network, addr string, conf *tls.Config, opts ...ClientOption) (*Client, error) {
	return DialPurePQ(network, addr, conf, opts...)
}

// Dial connects to addr over plaintext TCP (loopback/test path only).
func Dial(network, addr string, opts ...ClientOption) (*Client, error) {
	cfg := resolveClientConfig(opts...)
	conn, err := dialAdaptiveStriped(cfg.lanes, func() (transport.Conn, error) {
		return transport.Dial(network, addr)
	})
	if err != nil {
		return nil, err
	}
	return newClientWithConfig(conn, cfg), nil
}

// NewClient wraps an already-established transport.Conn.
func NewClient(conn transport.Conn, opts ...ClientOption) *Client {
	return newClientWithConfig(conn, resolveClientConfig(opts...))
}

// Close releases the underlying connection.
func (c *Client) Close() error { return c.conn.Close() }

// TLSState returns the underlying TLS connection state, or nil on plaintext.
func (c *Client) TLSState() *tls.ConnectionState { return c.conn.TLS() }

// VerifyPQ checks that the connection negotiated TLS 1.3 with a PQ KEM
// (MLKEM1024 or X25519MLKEM768).
func (c *Client) VerifyPQ() error { return transport.VerifyPQTLSState(c.conn.TLS()) }

// VerifyPurePQ checks that the connection negotiated 100% Pure-PQ TLS 1.3
// (MLKEM1024 + FIPS 204 ML-DSA certificates).
func (c *Client) VerifyPurePQ() error { return transport.VerifyPurePQTLSState(c.conn.TLS()) }

// Ready checks live end-to-end readiness of the S3 ZAP server (used by
// hanzo-cloud internal/driver/s3 startup & health probes).
func (c *Client) Ready(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	type result struct{ err error }
	done := make(chan result, 1)
	go func() {
		_, err := c.ListBuckets()
		done <- result{err: err}
	}()
	if ctx == nil {
		return (<-done).err
	}
	select {
	case r := <-done:
		return r.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) BucketExists(bucket string) (bool, error) {
	req, tok := objectwire.EncodeBucketExistsRequest(objectwire.BucketExistsRequestInput{Bucket: bucket})
	_, body, err := c.rpc.BucketExists(req)
	objectwire.PutBuf(tok)
	if err != nil {
		return false, decodeRPCError(err)
	}
	resp, err := objectwire.WrapBucketExistsResponse(body)
	if err != nil {
		return false, err
	}
	return resp.Exists(), nil
}

func (c *Client) MakeBucket(bucket, region string) error {
	req := objectwire.NewMakeBucketRequest(objectwire.MakeBucketRequestInput{Bucket: bucket, Region: region})
	_, _, err := c.rpc.MakeBucket(req)
	return decodeRPCError(err)
}

func (c *Client) ListBuckets() ([]BucketInfo, error) {
	_, body, err := c.rpc.ListBuckets(objectwire.NewListBucketsRequest())
	if err != nil {
		return nil, decodeRPCError(err)
	}
	resp, err := objectwire.WrapListBucketsResponse(body)
	if err != nil {
		return nil, err
	}
	bl := resp.Buckets()
	out := make([]BucketInfo, 0, bl.Length())
	bl.Each(func(_ int, elem zap.Object) bool {
		b := objectwire.BucketInfoFromObject(elem)
		var created time.Time
		if ts := b.CreationDateUnix(); ts > 0 {
			created = time.Unix(ts, 0).UTC()
		}
		out = append(out, BucketInfo{Name: b.Name(), CreationDate: created})
		return true
	})
	return out, nil
}

func (c *Client) RemoveBucket(bucket string, force bool) error {
	req := objectwire.NewRemoveBucketRequest(objectwire.RemoveBucketRequestInput{Bucket: bucket, Force: force})
	_, _, err := c.rpc.RemoveBucket(req)
	return decodeRPCError(err)
}

func (c *Client) StatObject(bucket, key string) (ObjectInfo, error) {
	req, tok := objectwire.EncodeStatObjectRequest(objectwire.StatObjectRequestInput{Bucket: bucket, Key: key})
	_, body, err := c.rpc.StatObject(req)
	objectwire.PutBuf(tok)
	if err != nil {
		return ObjectInfo{}, decodeRPCError(err)
	}
	resp, err := objectwire.WrapStatObjectResponse(body)
	if err != nil {
		return ObjectInfo{}, err
	}
	mod := timeFromUnixAndNs(resp.LastModifiedUnix(), resp.LastModifiedUnixNs())
	return ObjectInfo{
		Key:          resp.Key(),
		Size:         resp.Size(),
		ETag:         resp.Etag(),
		ContentType:  resp.ContentType(),
		CacheControl: resp.CacheControl(),
		Metadata:     readMetaList(resp.Metadata()),
		LastModified: mod,
	}, nil
}

// GetObject fetches an entire object over ZAP (convenience wrapper over
// GetObjectWithOptions).
func (c *Client) GetObject(bucket, key string) (data []byte, contentType, etag string, err error) {
	res, err := c.GetObjectWithOptions(bucket, key, GetOptions{})
	if err != nil {
		return nil, "", "", err
	}
	return res.Data, res.ContentType, res.ETag, nil
}

// GetObjectWithOptions fetches an object (optionally a byte range or with
// conditional ETags / max_bytes bound) over ZAP.
func (c *Client) GetObjectWithOptions(bucket, key string, opts GetOptions) (GetResult, error) {
	req, tok := objectwire.EncodeGetObjectRequest(objectwire.GetObjectRequestInput{
		Bucket:      bucket,
		Key:         key,
		HasRange:    opts.HasRange,
		RangeStart:  opts.RangeStart,
		RangeEnd:    opts.RangeEnd,
		IfMatch:     opts.IfMatch,
		IfNoneMatch: opts.IfNoneMatch,
		HasMaxBytes: opts.HasMaxBytes,
		MaxBytes:    opts.MaxBytes,
		ExactRange:  opts.ExactRange,
	})
	_, body, err := c.rpc.GetObject(req)
	objectwire.PutBuf(tok)
	if err != nil {
		return GetResult{}, decodeRPCError(err)
	}
	resp, err := objectwire.WrapGetObjectResponse(body)
	if err != nil {
		return GetResult{}, err
	}
	mod := timeFromUnixAndNs(resp.LastModifiedUnix(), resp.LastModifiedUnixNs())
	return GetResult{
		ObjectInfo: ObjectInfo{
			Key:          key,
			Size:         resp.Size(),
			ETag:         resp.Etag(),
			ContentType:  resp.ContentType(),
			CacheControl: resp.CacheControl(),
			Metadata:     readMetaList(resp.Metadata()),
			LastModified: mod,
		},
		Data:              resp.Data(),
		IsPartial:         resp.IsPartial(),
		ContentRangeStart: resp.ContentRangeStart(),
		ContentRangeEnd:   resp.ContentRangeEnd(),
	}, nil
}

// GetRange fetches exactly length bytes starting at offset. Any range that
// runs past EOF or is invalid returns ErrInvalidRange (never a short read).
func (c *Client) GetRange(bucket, key string, offset, length int64) ([]byte, error) {
	if offset < 0 || length < 0 {
		return nil, Errorf(ErrInvalidRange, "invalid range offset=%d length=%d", offset, length)
	}
	if length == 0 {
		info, err := c.StatObject(bucket, key)
		if err != nil {
			return nil, err
		}
		if offset > info.Size {
			return nil, Errorf(ErrInvalidRange, "range offset %d > size %d", offset, info.Size)
		}
		return []byte{}, nil
	}
	if offset > math.MaxInt64-length {
		return nil, Errorf(ErrInvalidRange, "range offset=%d length=%d overflows", offset, length)
	}
	res, err := c.GetObjectWithOptions(bucket, key, GetOptions{
		HasRange:   true,
		RangeStart: offset,
		RangeEnd:   offset + length - 1,
		ExactRange: true,
	})
	if err != nil {
		return nil, err
	}
	if int64(len(res.Data)) != length {
		return nil, Errorf(ErrInvalidRange, "range %d+%d returned %d bytes", offset, length, len(res.Data))
	}
	return res.Data, nil
}

// PutConditional writes data atomically with ifNoneMatch / ifMatch ETag
// preconditions. Payloads larger than objectwire.MaxSinglePutBytes fail with
// ErrTooLarge without sending anything over the wire.
func (c *Client) PutConditional(bucket, key string, data []byte, ifNoneMatch, ifMatch string) (PutResult, error) {
	if int64(len(data)) > objectwire.MaxSinglePutBytes {
		return PutResult{}, Errorf(ErrTooLarge, "conditional put of %d bytes exceeds single-request limit %d", len(data), objectwire.MaxSinglePutBytes)
	}
	return c.PutObjectWithOptions(bucket, key, data, PutOptions{
		IfNoneMatch: ifNoneMatch,
		IfMatch:     ifMatch,
	})
}

// PutObject stores an object over ZAP, returning its ETag (convenience wrapper
// over PutObjectWithOptions).
func (c *Client) PutObject(bucket, key string, data []byte, contentType string) (etag string, err error) {
	res, err := c.PutObjectWithOptions(bucket, key, data, PutOptions{ContentType: contentType})
	if err != nil {
		return "", err
	}
	return res.ETag, nil
}

// PutObjectWithOptions stores an object with metadata and optional CAS
// preconditions (IfMatch / IfNoneMatch).
func (c *Client) PutObjectWithOptions(bucket, key string, data []byte, opts PutOptions) (PutResult, error) {
	req, tok := objectwire.EncodePutObjectRequest(objectwire.PutObjectRequestInput{
		Bucket:       bucket,
		Key:          key,
		Data:         data,
		ContentType:  opts.ContentType,
		CacheControl: opts.CacheControl,
		Metadata:     metaToWire(opts.Metadata),
		IfMatch:      opts.IfMatch,
		IfNoneMatch:  opts.IfNoneMatch,
	})
	_, body, err := c.rpc.PutObject(req)
	objectwire.PutBuf(tok)
	if err != nil {
		return PutResult{}, decodeRPCError(err)
	}
	resp, err := objectwire.WrapPutObjectResponse(body)
	if err != nil {
		return PutResult{}, err
	}
	mod := timeFromUnixAndNs(resp.LastModifiedUnix(), resp.LastModifiedUnixNs())
	return PutResult{
		ETag:         resp.Etag(),
		Size:         resp.Size(),
		LastModified: mod,
	}, nil
}

func (c *Client) DeleteObject(bucket, key string) (bool, error) {
	req, tok := objectwire.EncodeDeleteObjectRequest(objectwire.DeleteObjectRequestInput{Bucket: bucket, Key: key})
	_, body, err := c.rpc.DeleteObject(req)
	objectwire.PutBuf(tok)
	if err != nil {
		return false, decodeRPCError(err)
	}
	resp, err := objectwire.WrapDeleteObjectResponse(body)
	if err != nil {
		return false, err
	}
	return resp.Deleted(), nil
}

func (c *Client) ListObjects(bucket string, opts ListOptions) (ListResult, error) {
	req, tok := objectwire.EncodeListObjectsRequest(objectwire.ListObjectsRequestInput{
		Bucket:    bucket,
		Prefix:    opts.Prefix,
		Delimiter: opts.Delimiter,
		Marker:    opts.Marker,
		MaxKeys:   opts.MaxKeys,
	})
	_, body, err := c.rpc.ListObjects(req)
	objectwire.PutBuf(tok)
	if err != nil {
		return ListResult{}, decodeRPCError(err)
	}
	resp, err := objectwire.WrapListObjectsResponse(body)
	if err != nil {
		return ListResult{}, err
	}
	ol := resp.Objects()
	objs := make([]ObjectInfo, 0, ol.Length())
	ol.Each(func(_ int, elem zap.Object) bool {
		o := objectwire.ObjectInfoFromObject(elem)
		mod := timeFromUnixAndNs(o.LastModifiedUnix(), o.LastModifiedUnixNs())
		objs = append(objs, ObjectInfo{
			Key:          o.Key(),
			Size:         o.Size(),
			ETag:         o.Etag(),
			ContentType:  o.ContentType(),
			CacheControl: o.CacheControl(),
			Metadata:     readMetaList(o.Metadata()),
			LastModified: mod,
		})
		return true
	})
	cpl := resp.CommonPrefixes()
	prefixes := make([]string, 0, cpl.Length())
	cpl.EachBytes(func(_ int, b []byte) bool {
		prefixes = append(prefixes, string(b))
		return true
	})
	return ListResult{
		Objects:        objs,
		CommonPrefixes: prefixes,
		NextMarker:     resp.NextMarker(),
		IsTruncated:    resp.IsTruncated(),
	}, nil
}

func (c *Client) CreateMultipartUpload(bucket, key string, opts PutOptions) (string, error) {
	req := objectwire.NewCreateMultipartUploadRequest(objectwire.CreateMultipartUploadRequestInput{
		Bucket:       bucket,
		Key:          key,
		ContentType:  opts.ContentType,
		CacheControl: opts.CacheControl,
		Metadata:     metaToWire(opts.Metadata),
	})
	_, body, err := c.rpc.CreateMultipartUpload(req)
	if err != nil {
		return "", decodeRPCError(err)
	}
	resp, err := objectwire.WrapCreateMultipartUploadResponse(body)
	if err != nil {
		return "", err
	}
	return resp.UploadId(), nil
}

func (c *Client) UploadPart(bucket, key, uploadID string, partNumber uint32, data []byte) (PartInfo, error) {
	req, tok := objectwire.EncodeUploadPartRequest(objectwire.UploadPartRequestInput{
		Bucket:     bucket,
		Key:        key,
		UploadId:   uploadID,
		PartNumber: partNumber,
		Data:       data,
	})
	_, body, err := c.rpc.UploadPart(req)
	objectwire.PutBuf(tok)
	if err != nil {
		return PartInfo{}, decodeRPCError(err)
	}
	resp, err := objectwire.WrapUploadPartResponse(body)
	if err != nil {
		return PartInfo{}, err
	}
	return PartInfo{
		PartNumber: partNumber,
		ETag:       resp.Etag(),
		Size:       resp.Size(),
	}, nil
}

func (c *Client) CompleteMultipartUpload(bucket, key, uploadID string, parts []CompletedPart) (PutResult, error) {
	return c.completeMultipartUpload(bucket, key, uploadID, parts, false)
}

// CompleteMultipartUploadIfAbsent returns ErrPreconditionFailed if the key
// exists at publication. A peer without atomic completion returns an error.
// Never downgrade to unconditional completion on an error.
func (c *Client) CompleteMultipartUploadIfAbsent(bucket, key, uploadID string, parts []CompletedPart) (PutResult, error) {
	return c.completeMultipartUpload(bucket, key, uploadID, parts, true)
}

func (c *Client) completeMultipartUpload(bucket, key, uploadID string, parts []CompletedPart, ifAbsent bool) (PutResult, error) {
	wireParts := make([]objectwire.CompletedPartInput, 0, len(parts))
	for _, p := range parts {
		wireParts = append(wireParts, objectwire.CompletedPartInput{
			PartNumber: p.PartNumber,
			Etag:       p.ETag,
		})
	}
	req := objectwire.NewCompleteMultipartUploadRequest(objectwire.CompleteMultipartUploadRequestInput{
		Bucket:   bucket,
		Key:      key,
		UploadId: uploadID,
		Parts:    wireParts,
	})
	complete := c.rpc.CompleteMultipartUpload
	if ifAbsent {
		complete = c.rpc.CompleteMultipartUploadIfAbsent
	}
	_, body, err := complete(req)
	if err != nil {
		return PutResult{}, decodeRPCError(err)
	}
	resp, err := objectwire.WrapCompleteMultipartUploadResponse(body)
	if err != nil {
		return PutResult{}, err
	}
	mod := timeFromUnixAndNs(resp.LastModifiedUnix(), resp.LastModifiedUnixNs())
	return PutResult{
		ETag:         resp.Etag(),
		Size:         resp.Size(),
		LastModified: mod,
	}, nil
}

func (c *Client) AbortMultipartUpload(bucket, key, uploadID string) error {
	req := objectwire.NewAbortMultipartUploadRequest(objectwire.AbortMultipartUploadRequestInput{
		Bucket:   bucket,
		Key:      key,
		UploadId: uploadID,
	})
	_, _, err := c.rpc.AbortMultipartUpload(req)
	return decodeRPCError(err)
}

func (c *Client) ListParts(bucket, key, uploadID string, marker, maxParts uint32) (ListPartsResult, error) {
	req := objectwire.NewListPartsRequest(objectwire.ListPartsRequestInput{
		Bucket:           bucket,
		Key:              key,
		UploadId:         uploadID,
		PartNumberMarker: marker,
		MaxParts:         maxParts,
	})
	_, body, err := c.rpc.ListParts(req)
	if err != nil {
		return ListPartsResult{}, decodeRPCError(err)
	}
	resp, err := objectwire.WrapListPartsResponse(body)
	if err != nil {
		return ListPartsResult{}, err
	}
	pl := resp.Parts()
	out := make([]PartInfo, 0, pl.Length())
	pl.Each(func(_ int, elem zap.Object) bool {
		p := objectwire.PartInfoFromObject(elem)
		var mod time.Time
		if ts := p.LastModifiedUnix(); ts > 0 {
			mod = time.Unix(ts, 0).UTC()
		}
		out = append(out, PartInfo{
			PartNumber:   p.PartNumber(),
			ETag:         p.Etag(),
			Size:         p.Size(),
			LastModified: mod,
		})
		return true
	})
	return ListPartsResult{
		Parts:                out,
		IsTruncated:          resp.IsTruncated(),
		NextPartNumberMarker: resp.NextPartNumberMarker(),
	}, nil
}
