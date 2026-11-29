package conformance_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func TestS3Conformance(t *testing.T) {
	endpoint := os.Getenv("S3_CONFORMANCE_ENDPOINT")
	if endpoint == "" {
		t.Skip("set S3_CONFORMANCE_ENDPOINT to a disposable loopback S3 server")
	}
	origin, err := url.Parse(endpoint)
	if err != nil || origin.Scheme != "http" || !net.ParseIP(origin.Hostname()).IsLoopback() ||
		origin.User != nil || origin.Path != "" || origin.ForceQuery || origin.RawQuery != "" || origin.Fragment != "" {
		t.Fatal("S3_CONFORMANCE_ENDPOINT must be an HTTP origin with a literal loopback IP")
	}

	accessKey, secretKey := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY")
	if accessKey == "" || secretKey == "" {
		t.Fatal("set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY for the local test server")
	}
	httpClient := &http.Client{
		Transport: &http.Transport{},
		Timeout:   15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	t.Cleanup(httpClient.CloseIdleConnections)
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		BaseEndpoint: aws.String(endpoint),
		HTTPClient:   httpClient,
		UsePathStyle: true,
		Retryer:      aws.NopRetryer{},
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	bucket := aws.String("s3-conformance-" + strings.ToLower(rand.Text()))
	_, err = client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket})
	must(t, "CreateBucket", err)
	bucketDeleted := false
	t.Cleanup(func() {
		if !bucketDeleted {
			cleanup(t, "DeleteBucket", func(ctx context.Context) error {
				_, err := client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: bucket})
				return err
			})
		}
	})
	_, err = client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: bucket})
	must(t, "HeadBucket", err)
	listed, err := client.ListBuckets(ctx, &s3.ListBucketsInput{Prefix: bucket})
	must(t, "ListBuckets", err)
	if len(listed.Buckets) != 1 || aws.ToString(listed.Buckets[0].Name) != *bucket {
		t.Fatalf("ListBuckets should return %q", *bucket)
	}

	t.Run("multipart_range_and_etag", func(t *testing.T) {
		key := aws.String("multipart.dat")
		first := bytes.Repeat([]byte{'a'}, 5<<20)
		last := []byte("final part")
		firstDigest, lastDigest := md5.Sum(first), md5.Sum(last)
		joinedDigest := md5.Sum(append(firstDigest[:], lastDigest[:]...))
		wantETag := fmt.Sprintf("\"%x-2\"", joinedDigest)

		upload, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: bucket, Key: key})
		must(t, "CreateMultipartUpload", err)
		completed := false
		t.Cleanup(func() {
			if !completed {
				cleanup(t, "AbortMultipartUpload", func(ctx context.Context) error {
					_, err := client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: bucket, Key: key, UploadId: upload.UploadId})
					return err
				})
			}
		})
		var parts []types.CompletedPart
		partDigests := [][md5.Size]byte{firstDigest, lastDigest}
		for i, body := range [][]byte{first, last} {
			partNumber := aws.Int32(int32(i + 1))
			part, err := client.UploadPart(ctx, &s3.UploadPartInput{
				Bucket: bucket, Key: key, UploadId: upload.UploadId, PartNumber: partNumber, Body: bytes.NewReader(body),
			})
			must(t, "UploadPart", err)
			equal(t, "part ETag", aws.ToString(part.ETag), fmt.Sprintf("\"%x\"", partDigests[i]))
			parts = append(parts, types.CompletedPart{PartNumber: partNumber, ETag: part.ETag})
		}
		finished, err := client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket: bucket, Key: key, UploadId: upload.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		})
		must(t, "CompleteMultipartUpload", err)
		completed = true
		deleteObject(t, client, bucket, key)
		equal(t, "completed ETag", aws.ToString(finished.ETag), wantETag)

		head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket, Key: key})
		must(t, "HeadObject", err)
		equal(t, "HEAD ETag", aws.ToString(head.ETag), wantETag)

		total := len(first) + len(last)
		full, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key})
		must(t, "GET completed multipart object", err)
		fullBody := readBody(t, full.Body)
		if len(fullBody) != total || !bytes.Equal(fullBody[:len(first)], first) || !bytes.Equal(fullBody[len(first):], last) {
			t.Fatalf("completed multipart object differs from the uploaded parts (got %d bytes, want %d)", len(fullBody), total)
		}
		equal(t, "full GET ETag", aws.ToString(full.ETag), wantETag)

		start, end := len(first)-2, len(first)+2
		got, err := client.GetObject(ctx, &s3.GetObjectInput{
			Bucket: bucket, Key: key, Range: aws.String(fmt.Sprintf("bytes=%d-%d", start, end)),
		})
		must(t, "range GET across part boundary", err)
		body := readBody(t, got.Body)
		response, ok := middleware.GetRawResponse(got.ResultMetadata).(*smithyhttp.Response)
		if !ok || response.StatusCode != http.StatusPartialContent {
			t.Fatal("range GET did not return HTTP 206")
		}
		equal(t, "Content-Range", aws.ToString(got.ContentRange), fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		equal(t, "range GET ETag", aws.ToString(got.ETag), wantETag)
		equal(t, "range bytes", string(body), "aafin")

		suffix, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key, Range: aws.String("bytes=-4")})
		must(t, "suffix range GET", err)
		suffixBody := readBody(t, suffix.Body)
		suffixResponse, ok := middleware.GetRawResponse(suffix.ResultMetadata).(*smithyhttp.Response)
		if !ok || suffixResponse.StatusCode != http.StatusPartialContent {
			t.Fatal("suffix range GET did not return HTTP 206")
		}
		equal(t, "suffix Content-Range", aws.ToString(suffix.ContentRange), fmt.Sprintf("bytes %d-%d/%d", total-4, total-1, total))
		equal(t, "suffix bytes", string(suffixBody), "part")

		invalid, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key, Range: aws.String(fmt.Sprintf("bytes=%d-", total))})
		if invalid != nil {
			invalid.Body.Close()
		}
		wantErrorCode(t, err, "InvalidRange")
		var responseError *smithyhttp.ResponseError
		if !errors.As(err, &responseError) || responseError.HTTPStatusCode() != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("out-of-bounds byte range should return HTTP 416, got %v", err)
		}
	})

	t.Run("presigned_put_and_get", func(t *testing.T) {
		key := aws.String("with space/presigned.txt")
		payload := []byte("presigned round trip")
		wantETag := fmt.Sprintf("\"%x\"", md5.Sum(payload))
		presign := s3.NewPresignClient(client, s3.WithPresignExpires(time.Minute))
		put, err := presign.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key})
		must(t, "PresignPutObject", err)
		putReply := request(t, ctx, httpClient, put.Method, put.URL, put.SignedHeader, payload)
		defer putReply.Body.Close()
		if putReply.StatusCode != http.StatusOK {
			t.Fatalf("presigned PUT: HTTP %d", putReply.StatusCode)
		}
		deleteObject(t, client, bucket, key)
		equal(t, "presigned PUT ETag", putReply.Header.Get("ETag"), wantETag)

		get, err := presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key})
		must(t, "PresignGetObject", err)
		getReply := request(t, ctx, httpClient, get.Method, get.URL, get.SignedHeader, nil)
		if getReply.StatusCode != http.StatusOK {
			getReply.Body.Close()
			t.Fatalf("presigned GET: HTTP %d", getReply.StatusCode)
		}
		body := readBody(t, getReply.Body)
		equal(t, "presigned GET ETag", getReply.Header.Get("ETag"), wantETag)
		equal(t, "presigned GET bytes", string(body), string(payload))
	})

	_, err = client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: bucket})
	must(t, "DeleteBucket", err)
	bucketDeleted = true
	_, err = client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: bucket})
	wantErrorCode(t, err, "NotFound")
}

func deleteObject(t *testing.T, client *s3.Client, bucket, key *string) {
	t.Helper()
	t.Cleanup(func() {
		cleanup(t, "DeleteObject", func(ctx context.Context) error {
			_, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: bucket, Key: key})
			return err
		})
	})
}

func cleanup(t *testing.T, operation string, run func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := run(ctx); err != nil {
		t.Errorf("%s cleanup: %v", operation, err)
	}
}

func request(t *testing.T, ctx context.Context, client *http.Client, method, address string, headers http.Header, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	must(t, "build presigned request", err)
	req.Header = headers.Clone()
	response, err := client.Do(req)
	if err != nil {
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err // Keep the signed URL out of test output.
		}
		t.Fatalf("send presigned %s: %v", method, err)
	}
	return response
}

func readBody(t *testing.T, body io.ReadCloser) []byte {
	t.Helper()
	defer body.Close()
	data, err := io.ReadAll(body)
	must(t, "read response body", err)
	return data
}

func must(t *testing.T, operation string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", operation, err)
	}
}

func equal(t *testing.T, field, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %q, want %q", field, got, want)
	}
}

func wantErrorCode(t *testing.T, err error, want string) {
	t.Helper()
	var apiError smithy.APIError
	if !errors.As(err, &apiError) || apiError.ErrorCode() != want {
		t.Fatalf("S3 error = %v, want %s", err, want)
	}
}
