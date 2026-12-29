package http

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"hanzo.ai/s3/s3/util"
	"hanzo.ai/s3/s3/util/mem"
	"hanzo.ai/s3/s3/util/request_id"

	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"hanzo.ai/s3/s3/glog"

	"hanzo.ai/s3/s3/security"
	util_http_client "hanzo.ai/s3/s3/util/http/client"
)

var ErrNotFound = fmt.Errorf("not found")

// Missing routing information is not evidence that persisted data was deleted.
var ErrNoChunkLocations = errors.New("no chunk locations available")
var ErrTooManyRequests = fmt.Errorf("too many requests")

type jwtSigningReadConfig struct {
	key     security.SigningKey
	expires int
}

var (
	jwtSigningReadConfigPtr atomic.Pointer[jwtSigningReadConfig]
	loadJwtConfigOnce       sync.Once
)

func AppendQueryParameter(rawURL, key, value string) string {
	encoded := url.Values{key: []string{value}}.Encode()
	fragment := ""
	if fragmentIndex := strings.Index(rawURL, "#"); fragmentIndex >= 0 {
		fragment = rawURL[fragmentIndex:]
		rawURL = rawURL[:fragmentIndex]
	}

	var result string
	switch {
	case strings.Contains(rawURL, "?"):
		if strings.HasSuffix(rawURL, "?") || strings.HasSuffix(rawURL, "&") {
			result = rawURL + encoded
		} else {
			result = rawURL + "&" + encoded
		}
	default:
		result = rawURL + "?" + encoded
	}
	return result + fragment
}

func loadJwtConfig() {
	v := util.GetViper()
	jwtSigningReadConfigPtr.Store(&jwtSigningReadConfig{
		key:     security.SigningKey(v.GetString("jwt.signing.read.key")),
		expires: v.GetInt("jwt.signing.read.expires_after_seconds"),
	})
}

// ReloadJwtSigningReadConfig re-reads the volume read-signing key from the
// already-reloaded security config, so operators can rotate it via SIGHUP
// without restarting the process.
func ReloadJwtSigningReadConfig() {
	loadJwtConfig()
}

func Post(url string, values url.Values) ([]byte, error) {
	r, err := GetGlobalHttpClient().PostForm(url, values)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if r.StatusCode >= 400 {
		if err != nil {
			return nil, fmt.Errorf("%s: %d - %s", url, r.StatusCode, string(b))
		} else {
			return nil, fmt.Errorf("%s: %s", url, r.Status)
		}
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

// hanzo.ai/s3/unmaintained/repeated_vacuum/repeated_vacuum.go
// may need increasing http.Client.Timeout
func Get(url string) ([]byte, bool, error) {
	return GetAuthenticated(url, "")
}

func GetAuthenticated(url, jwt string) ([]byte, bool, error) {
	return getAuthenticated(context.Background(), url, jwt, false)
}

func getAuthenticated(ctx context.Context, url, jwt string, chunk bool) ([]byte, bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, true, err
	}
	maybeAddAuth(request, jwt)
	request.Header.Add("Accept-Encoding", "gzip")

	response, err := GetGlobalHttpClient().Do(request)
	if err != nil {
		return nil, true, err
	}
	defer CloseResponse(response)

	// Classify before decoding an error page. Only chunk replicas can
	// recover a 404 from another location, never generic metadata GETs.
	if chunk && response.StatusCode >= 400 {
		// Keep the encrypted path's original error classification for
		// persisted log replay, which skips ErrNotFound as deleted data.
		if response.StatusCode == http.StatusNotFound {
			return nil, true, chunkHTTPStatus(http.StatusNotFound)
		}
		retry, err := chunkStatusError(response)
		return nil, retry, err
	}

	var reader io.ReadCloser
	switch response.Header.Get("Content-Encoding") {
	case "gzip":
		reader, err = gzip.NewReader(response.Body)
		if err != nil {
			return nil, true, err
		}
		defer reader.Close()
	default:
		reader = response.Body
	}

	b, err := io.ReadAll(reader)
	if response.StatusCode >= 400 {
		retryable := response.StatusCode >= 500
		return nil, retryable, fmt.Errorf("%s: %s", url, response.Status)
	}
	if err != nil {
		return nil, false, err
	}
	return b, false, nil
}

func Head(url string) (http.Header, error) {
	r, err := GetGlobalHttpClient().Head(url)
	if err != nil {
		return nil, err
	}
	defer CloseResponse(r)
	if r.StatusCode >= 400 {
		return nil, fmt.Errorf("%s: %s", url, r.Status)
	}
	return r.Header, nil
}

func maybeAddAuth(req *http.Request, jwt string) {
	if jwt != "" {
		req.Header.Set("Authorization", "BEARER "+string(jwt))
	}
}

func Delete(url string, jwt string) error {
	req, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		return err
	}
	maybeAddAuth(req, jwt)
	resp, e := GetGlobalHttpClient().Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusNoContent, http.StatusAccepted, http.StatusOK:
		return nil
	}
	m := make(map[string]interface{})
	if e := json.Unmarshal(body, &m); e == nil {
		if s, ok := m["error"].(string); ok {
			return errors.New(s)
		}
	}
	return errors.New(string(body))
}

func DeleteProxied(url string, jwt string) (body []byte, httpStatus int, err error) {
	req, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		return
	}
	maybeAddAuth(req, jwt)
	resp, err := GetGlobalHttpClient().Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return
	}
	httpStatus = resp.StatusCode
	return
}

func GetBufferStream(url string, values url.Values, allocatedBytes []byte, eachBuffer func([]byte)) error {
	r, err := GetGlobalHttpClient().PostForm(url, values)
	if err != nil {
		return err
	}
	defer CloseResponse(r)
	if r.StatusCode != 200 {
		return fmt.Errorf("%s: %s", url, r.Status)
	}
	for {
		n, err := r.Body.Read(allocatedBytes)
		if n > 0 {
			eachBuffer(allocatedBytes[:n])
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func GetUrlStream(url string, values url.Values, readFn func(io.Reader) error) error {
	r, err := GetGlobalHttpClient().PostForm(url, values)
	if err != nil {
		return err
	}
	defer CloseResponse(r)
	if r.StatusCode != 200 {
		return fmt.Errorf("%s: %s", url, r.Status)
	}
	return readFn(r.Body)
}

func DownloadFile(fileUrl string, jwt string, offset ...int64) (filename string, header http.Header, resp *http.Response, e error) {
	return DownloadFileWithClient(GetGlobalHttpClient(), fileUrl, jwt, offset...)
}

// DownloadFileWithClient is like DownloadFile but uses the provided HTTP client
// instead of the global one. This is used by filer.sync to download from
// remote clusters that use different TLS certificates.
func DownloadFileWithClient(client *util_http_client.HTTPClient, fileUrl string, jwt string, offset ...int64) (filename string, header http.Header, resp *http.Response, e error) {
	if client == nil {
		return "", nil, nil, fmt.Errorf("nil HTTP client in DownloadFileWithClient")
	}
	req, err := http.NewRequest(http.MethodGet, fileUrl, nil)
	if err != nil {
		return "", nil, nil, err
	}

	maybeAddAuth(req, jwt)

	var rangeOffset int64
	if len(offset) > 0 {
		rangeOffset = offset[0]
	}
	if rangeOffset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", rangeOffset))
	}

	response, err := client.Do(req)
	if err != nil {
		return "", nil, nil, err
	}

	if rangeOffset > 0 {
		expected := fmt.Sprintf("bytes %d-", rangeOffset)
		if response.StatusCode != http.StatusPartialContent ||
			!strings.HasPrefix(response.Header.Get("Content-Range"), expected) {
			CloseResponse(response)
			return "", nil, nil, fmt.Errorf("range request %q to %s returned %s with Content-Range %q",
				req.Header.Get("Range"), fileUrl, response.Status, response.Header.Get("Content-Range"))
		}
	}

	header = response.Header
	contentDisposition := response.Header["Content-Disposition"]
	if len(contentDisposition) > 0 {
		idx := strings.Index(contentDisposition[0], "filename=")
		if idx != -1 {
			filename = contentDisposition[0][idx+len("filename="):]
			filename = strings.Trim(filename, "\"")
		}
	}
	resp = response
	return
}

func Do(req *http.Request) (resp *http.Response, err error) {
	return GetGlobalHttpClient().Do(req)
}

func NormalizeUrl(url string) (string, error) {
	return GetGlobalHttpClient().NormalizeHttpScheme(url)
}

func ReadUrl(ctx context.Context, fileUrl string, cipherKey []byte, isContentCompressed bool, isFullChunk bool, offset int64, size int, buf []byte) (int64, error) {

	if cipherKey != nil {
		var n int
		_, err := readEncryptedUrl(ctx, fileUrl, "", cipherKey, isContentCompressed, isFullChunk, offset, size, func(data []byte) {
			n = copy(buf, data)
		})
		return int64(n), err
	}

	req, err := http.NewRequest(http.MethodGet, fileUrl, nil)
	if err != nil {
		return 0, err
	}
	if !isFullChunk {
		req.Header.Add("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+int64(size)-1))
	} else {
		req.Header.Set("Accept-Encoding", "gzip")
	}

	r, err := GetGlobalHttpClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer CloseResponse(r)

	if r.StatusCode >= 400 {
		return 0, fmt.Errorf("%s: %s", fileUrl, r.Status)
	}

	var reader io.ReadCloser
	contentEncoding := r.Header.Get("Content-Encoding")
	switch contentEncoding {
	case "gzip":
		reader, err = gzip.NewReader(r.Body)
		if err != nil {
			return 0, err
		}
		defer reader.Close()
	default:
		reader = r.Body
	}

	var (
		i, m int
		n    int64
	)

	// refers to https://github.com/golang/go/blob/master/src/bytes/buffer.go#L199
	// commit id c170b14c2c1cfb2fd853a37add92a82fd6eb4318
	for {
		m, err = reader.Read(buf[i:])
		i += m
		n += int64(m)
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		if n == int64(len(buf)) {
			break
		}
	}
	// drains the response body to avoid memory leak
	data, _ := io.ReadAll(reader)
	if len(data) != 0 {
		glog.V(1).InfofCtx(ctx, "%s reader has remaining %d bytes", contentEncoding, len(data))
	}
	return n, err
}

type chunkHTTPStatus int

func (s chunkHTTPStatus) Error() string { return fmt.Sprintf("HTTP %d", s) }

// chunkReadError hides locations, queries and response details even in
// downstream logs. Unwrap retains errors.Is/As for caller decisions.
type chunkReadError struct{ cause error }

func (e *chunkReadError) Unwrap() error { return e.cause }
func (e *chunkReadError) Error() string {
	// Some backup sinks flatten wrapped errors to text. Keep the canonical
	// missing-object marker without echoing a URL or a remote status line.
	// A routed HTTP 404 without ErrNotFound remains a distinct failure.
	if errors.Is(e.cause, ErrNotFound) {
		return "chunk read failed: 404 Not Found: not found"
	}
	return "chunk read failed: " + ChunkReadReason(e.cause)
}

// SafeChunkError hides untrusted error text while preserving its cause.
func SafeChunkError(err error) error {
	if err == nil {
		return nil
	}
	return &chunkReadError{cause: err}
}

// ChunkReadReason returns only fixed categories or a numeric HTTP status.
func ChunkReadReason(err error) string {
	var status chunkHTTPStatus
	switch {
	case errors.As(err, &status):
		return status.Error()
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrTooManyRequests):
		return "rate_limited"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "short_response"
	case errors.Is(err, errChunkTooLong):
		return "long_response"
	default:
		return "other"
	}
}

func chunkStatusError(r *http.Response) (bool, error) {
	switch r.StatusCode {
	case http.StatusNotFound:
		return true, ErrNotFound
	case http.StatusTooManyRequests:
		return false, ErrTooManyRequests
	}
	return r.StatusCode >= 499, chunkHTTPStatus(r.StatusCode)
}

var errChunkTooLong = errors.New("decoded chunk exceeds expected length")

func ReadUrlAsStream(ctx context.Context, fileUrl, jwt string, cipherKey []byte, isContentGzipped bool, isFullChunk bool, offset int64, size int, fn func(data []byte)) (retryable bool, err error) {
	defer func() { err = SafeChunkError(err) }()
	if offset < 0 || size < 0 {
		return false, errors.New("invalid chunk range")
	}
	if cipherKey != nil {
		return readEncryptedUrl(ctx, fileUrl, jwt, cipherKey, isContentGzipped, isFullChunk, offset, size, fn)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileUrl, nil)
	if err != nil {
		return false, err
	}
	maybeAddAuth(req, jwt)

	if isFullChunk {
		req.Header.Add("Accept-Encoding", "gzip")
	} else {
		req.Header.Add("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+int64(size)-1))
	}
	request_id.InjectToRequest(ctx, req)

	r, err := GetGlobalHttpClient().Do(req)
	if err != nil {
		return true, err
	}
	defer CloseResponse(r)
	if r.StatusCode >= 400 {
		return chunkStatusError(r)
	}

	var reader io.ReadCloser
	contentEncoding := r.Header.Get("Content-Encoding")
	switch contentEncoding {
	case "gzip":
		reader, err = gzip.NewReader(r.Body)
		if err != nil {
			return true, err
		}
		defer reader.Close()
	default:
		reader = r.Body
	}

	// A full manifest is fetched without a known size (zero).
	remaining := size
	var m int
	buf := mem.Allocate(256 * 1024)
	defer mem.Free(buf)

	for {
		// Check for context cancellation before each read
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		default:
		}

		m, err = reader.Read(buf)
		if m > 0 {
			if size > 0 {
				if m > remaining {
					return true, errChunkTooLong
				}
				remaining -= m
			}
			fn(buf[:m])
		}
		if err == io.EOF {
			if remaining != 0 {
				return true, io.ErrUnexpectedEOF
			}
			return false, nil
		}
		if err != nil {
			return true, err
		}
	}

}

func readEncryptedUrl(ctx context.Context, fileUrl, jwt string, cipherKey []byte, isContentCompressed bool, isFullChunk bool, offset int64, size int, fn func(data []byte)) (bool, error) {
	encryptedData, retryable, err := getAuthenticated(ctx, fileUrl, jwt, true)
	if err != nil {
		return retryable, fmt.Errorf("fetch chunk: %w", err)
	}
	decryptedData, err := util.Decrypt(encryptedData, util.CipherKey(cipherKey))
	if err != nil {
		return false, fmt.Errorf("decrypt chunk: %w", err)
	}
	if isContentCompressed {
		decryptedData, err = util.DecompressData(decryptedData)
		if err != nil {
			return true, fmt.Errorf("decompress chunk: %w", err)
		}
	}
	if size > len(decryptedData) || offset > int64(len(decryptedData)-size) {
		return true, io.ErrUnexpectedEOF
	}
	if isFullChunk {
		if size > 0 && len(decryptedData) != size {
			return true, errChunkTooLong
		}
		fn(decryptedData)
	} else {
		sliceEnd := int(offset) + size
		fn(decryptedData[int(offset):sliceEnd])
	}
	return false, nil
}

func ReadUrlAsReaderCloser(fileUrl string, jwt string, rangeHeader string) (*http.Response, io.ReadCloser, error) {

	req, err := http.NewRequest(http.MethodGet, fileUrl, nil)
	if err != nil {
		return nil, nil, err
	}
	if rangeHeader != "" {
		req.Header.Add("Range", rangeHeader)
	} else {
		req.Header.Add("Accept-Encoding", "gzip")
	}

	maybeAddAuth(req, jwt)

	r, err := GetGlobalHttpClient().Do(req)
	if err != nil {
		return nil, nil, err
	}
	if r.StatusCode >= 400 {
		CloseResponse(r)
		return nil, nil, fmt.Errorf("%s: %s", fileUrl, r.Status)
	}

	var reader io.ReadCloser
	contentEncoding := r.Header.Get("Content-Encoding")
	switch contentEncoding {
	case "gzip":
		reader, err = gzip.NewReader(r.Body)
		if err != nil {
			return nil, nil, err
		}
	default:
		reader = r.Body
	}

	return r, reader, nil
}

func CloseResponse(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	reader := &CountingReader{reader: resp.Body}
	io.Copy(io.Discard, reader)
	resp.Body.Close()
	if reader.BytesRead > 0 {
		glog.V(1).Infof("response leftover %d bytes", reader.BytesRead)
	}
}

func CloseRequest(req *http.Request) {
	reader := &CountingReader{reader: req.Body}
	io.Copy(io.Discard, reader)
	req.Body.Close()
	if reader.BytesRead > 0 {
		glog.V(1).Infof("request leftover %d bytes", reader.BytesRead)
	}
}

type CountingReader struct {
	reader    io.Reader
	BytesRead int
}

func (r *CountingReader) Read(p []byte) (n int, err error) {
	n, err = r.reader.Read(p)
	r.BytesRead += n
	return n, err
}

func RetriedFetchChunkData(ctx context.Context, buffer []byte, urlStrings []string, cipherKey []byte, isGzipped bool, isFullChunk bool, offset int64, fileId string) (n int, err error) {
	// Never let an invalid prefix appear complete to io.ReadFull, which
	// discards a final error once the returned byte count fills its buffer.
	defer func() {
		if err != nil {
			clear(buffer)
			n = 0
		}
	}()
	if len(urlStrings) == 0 {
		return 0, ErrNoChunkLocations
	}
	if len(buffer) == 0 {
		return 0, nil
	}

	loadJwtConfigOnce.Do(loadJwtConfig)
	var jwt security.EncodedJwt
	if cfg := jwtSigningReadConfigPtr.Load(); cfg != nil && len(cfg.key) > 0 {
		jwt = security.GenJwtForVolumeServer(cfg.key, cfg.expires, fileId)
	}

	// For unencrypted, non-gzipped full chunks, use direct buffer read
	// This avoids the 64KB intermediate buffer and callback overhead
	if cipherKey == nil && !isGzipped && isFullChunk {
		return retriedFetchChunkDataDirect(ctx, buffer, urlStrings, string(jwt))
	}

	var shouldRetry bool

	for waitTime := time.Second; waitTime < util.RetryWaitTime; waitTime += waitTime / 2 {
		// Check for context cancellation before starting retry loop
		select {
		case <-ctx.Done():
			return n, ctx.Err()
		default:
		}

		for _, urlString := range urlStrings {
			// Check for context cancellation before each volume server request
			select {
			case <-ctx.Done():
				return n, ctx.Err()
			default:
			}

			n = 0
			if strings.Contains(urlString, "%") {
				urlString = url.PathEscape(urlString)
			}
			shouldRetry, err = ReadUrlAsStream(ctx, AppendQueryParameter(urlString, "readDeleted", "true"), string(jwt), cipherKey, isGzipped, isFullChunk, offset, len(buffer), func(data []byte) {
				// Check for context cancellation during data processing
				select {
				case <-ctx.Done():
					// Stop processing data when context is cancelled
					return
				default:
				}

				n += copy(buffer[n:], data)
			})
			if err == nil && n != len(buffer) {
				if ctx.Err() != nil {
					return n, ctx.Err()
				}
				shouldRetry, err = true, io.ErrUnexpectedEOF
			}
			if !shouldRetry {
				break
			}
			if err != nil {
				glog.V(0).Infof("replica read failed: %s", ChunkReadReason(err))
			} else {
				break
			}
		}
		if err != nil && shouldRetry {
			glog.V(0).Infof("retry reading in %v", waitTime)
			// Sleep with proper context cancellation and timer cleanup
			timer := time.NewTimer(waitTime)
			select {
			case <-ctx.Done():
				timer.Stop()
				return n, ctx.Err()
			case <-timer.C:
				// Continue with retry
			}
		} else {
			break
		}
	}

	return n, err

}

// retriedFetchChunkDataDirect reads chunk data directly into the buffer without
// intermediate buffering. This reduces memory copies and improves throughput
// for large chunk reads.
func retriedFetchChunkDataDirect(ctx context.Context, buffer []byte, urlStrings []string, jwt string) (n int, err error) {
	var shouldRetry bool

	for waitTime := time.Second; waitTime < util.RetryWaitTime; waitTime += waitTime / 2 {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		default:
		}

		for _, urlString := range urlStrings {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			default:
			}

			n, shouldRetry, err = readUrlDirectToBuffer(ctx, AppendQueryParameter(urlString, "readDeleted", "true"), jwt, buffer)
			if err == nil {
				return n, nil
			}
			if !shouldRetry {
				break
			}
			glog.V(0).Infof("replica read failed: %s", ChunkReadReason(err))
		}

		if err != nil && shouldRetry {
			glog.V(0).Infof("retry reading in %v", waitTime)
			timer := time.NewTimer(waitTime)
			select {
			case <-ctx.Done():
				timer.Stop()
				return 0, ctx.Err()
			case <-timer.C:
			}
		} else {
			break
		}
	}

	return n, err
}

// readUrlDirectToBuffer reads HTTP response directly into the provided buffer,
// avoiding intermediate buffer allocations and copies.
func readUrlDirectToBuffer(ctx context.Context, fileUrl, jwt string, buffer []byte) (n int, retryable bool, err error) {
	defer func() { err = SafeChunkError(err) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileUrl, nil)
	if err != nil {
		return 0, false, err
	}
	maybeAddAuth(req, jwt)
	request_id.InjectToRequest(ctx, req)

	r, err := GetGlobalHttpClient().Do(req)
	if err != nil {
		return 0, true, err
	}
	defer CloseResponse(r)

	if r.StatusCode >= 400 {
		retryable, err = chunkStatusError(r)
		return 0, retryable, err
	}

	// Read directly into the buffer without intermediate copying
	// This is significantly faster for large chunks (16MB+)
	var totalRead int
	for totalRead < len(buffer) {
		select {
		case <-ctx.Done():
			return totalRead, false, ctx.Err()
		default:
		}

		m, readErr := r.Body.Read(buffer[totalRead:])
		totalRead += m
		if readErr != nil {
			if readErr == io.EOF {
				// Return io.ErrUnexpectedEOF if we haven't filled the buffer
				// This prevents silent data corruption from truncated responses
				if totalRead < len(buffer) {
					return totalRead, true, io.ErrUnexpectedEOF
				}
				return totalRead, false, nil
			}
			return totalRead, true, readErr
		}
	}

	// Reading exactly len(buffer) bytes need not have consumed the body.
	// Require EOF, including any transparent decoder's trailer checks.
	var extra [1]byte
	if n, err := io.ReadFull(r.Body, extra[:]); n > 0 {
		return totalRead, true, errChunkTooLong
	} else if err != io.EOF {
		return totalRead, true, err
	}
	return totalRead, false, nil
}
