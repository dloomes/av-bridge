package maps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithymiddleware "github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

var (
	errNotFound    = errors.New("object not found")
	errChanged     = errors.New("object changed since it was read")
	errNotModified = errors.New("object not modified")
)

// maxObjectRead caps a whole-object read (the postcode index is ~26 MB).
const maxObjectRead = 256 << 20

// objectInfo describes the object a read came from.
type objectInfo struct {
	etag string
	size uint64 // whole object, not just the range read
}

// objectSource reads the map files from S3 or a local directory.
type objectSource interface {
	// readRange returns up to n bytes of key from off (fewer at the end of
	// the object), never more, and the object's ETag and size. With
	// ifMatch set, a different object yields errChanged.
	readRange(ctx context.Context, key string, off, n int64, ifMatch string) ([]byte, objectInfo, error)
	// readAll returns the whole object (at most maxObjectRead bytes) and its
	// ETag; errNotModified when its ETag is ifNoneMatch.
	readAll(ctx context.Context, key, ifNoneMatch string) ([]byte, string, error)
}

// readCapped reads at most limit bytes from r and fails if there are more.
func readCapped(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("response larger than the %d bytes asked for", limit)
	}
	return b, nil
}

// ── S3 ──────────────────────────────────────────────────────────────────────

// s3HeaderTimeout bounds how long S3 may take to start answering; callers
// also put a deadline on each whole request.
const s3HeaderTimeout = 10 * time.Second

type s3Source struct {
	client *s3.Client
	bucket string
}

func newS3Source(ctx context.Context, bucket string) (*s3Source, error) {
	opts := []func(*config.LoadOptions) error{
		config.WithHTTPClient(awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
			t.ResponseHeaderTimeout = s3HeaderTimeout
		})),
	}
	// ECS sets AWS_REGION; default to London for anywhere that doesn't.
	if os.Getenv("AWS_REGION") == "" && os.Getenv("AWS_DEFAULT_REGION") == "" {
		opts = append(opts, config.WithRegion("eu-west-2"))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return &s3Source{client: s3.NewFromConfig(cfg), bucket: bucket}, nil
}

// statusOf is the HTTP status of the response behind an SDK result.
func statusOf(md smithymiddleware.Metadata) int {
	if resp, ok := awsmiddleware.GetRawResponse(md).(*smithyhttp.Response); ok {
		return resp.StatusCode
	}
	return 0
}

func (s *s3Source) readRange(ctx context.Context, key string, off, n int64, ifMatch string) ([]byte, objectInfo, error) {
	if off < 0 || n <= 0 {
		return nil, objectInfo{}, fmt.Errorf("bad range %d+%d", off, n)
	}
	in := &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
		Range:  aws.String(fmt.Sprintf("bytes=%d-%d", off, off+n-1)),
	}
	if ifMatch != "" {
		in.IfMatch = aws.String(ifMatch)
	}
	out, err := s.client.GetObject(ctx, in)
	if err != nil {
		return nil, objectInfo{}, mapS3Error(err)
	}
	defer out.Body.Close()
	if code := statusOf(out.ResultMetadata); code != http.StatusPartialContent {
		return nil, objectInfo{}, fmt.Errorf("S3 range read of %s answered %d, want 206", key, code)
	}
	size, err := contentRangeTotal(aws.ToString(out.ContentRange))
	if err != nil {
		return nil, objectInfo{}, err
	}
	b, err := readCapped(out.Body, n)
	if err != nil {
		return nil, objectInfo{}, fmt.Errorf("S3 range read of %s: %w", key, err)
	}
	return b, objectInfo{etag: aws.ToString(out.ETag), size: size}, nil
}

// contentRangeTotal parses the object size from "bytes 0-16383/1490061054".
func contentRangeTotal(cr string) (uint64, error) {
	i := strings.LastIndexByte(cr, '/')
	if !strings.HasPrefix(cr, "bytes ") || i < 0 {
		return 0, fmt.Errorf("unexpected Content-Range %q", cr)
	}
	total, err := strconv.ParseUint(cr[i+1:], 10, 63)
	if err != nil {
		return 0, fmt.Errorf("unexpected Content-Range %q", cr)
	}
	return total, nil
}

func (s *s3Source) readAll(ctx context.Context, key, ifNoneMatch string) ([]byte, string, error) {
	in := &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)}
	if ifNoneMatch != "" {
		in.IfNoneMatch = aws.String(ifNoneMatch)
	}
	out, err := s.client.GetObject(ctx, in)
	if err != nil {
		return nil, "", mapS3Error(err)
	}
	defer out.Body.Close()
	if code := statusOf(out.ResultMetadata); code != http.StatusOK {
		return nil, "", fmt.Errorf("S3 read of %s answered %d, want 200", key, code)
	}
	b, err := readCapped(out.Body, maxObjectRead)
	if err != nil {
		return nil, "", fmt.Errorf("S3 read of %s: %w", key, err)
	}
	return b, aws.ToString(out.ETag), nil
}

func mapS3Error(err error) error {
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		switch re.HTTPStatusCode() {
		case http.StatusNotModified:
			return errNotModified
		case http.StatusPreconditionFailed:
			return errChanged
		case http.StatusNotFound:
			return fmt.Errorf("%w: %v", errNotFound, err)
		}
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return fmt.Errorf("%w: %v", errNotFound, err)
		case "PreconditionFailed":
			return errChanged
		}
	}
	return err
}

// ── Local directory (development) ───────────────────────────────────────────

type localSource struct{ dir string }

func (s localSource) open(key string) (*os.File, objectInfo, error) {
	f, err := os.Open(filepath.Join(s.dir, filepath.FromSlash(key))) // #nosec G304 -- key comes from server config, not the request
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, objectInfo{}, fmt.Errorf("%w: %v", errNotFound, err)
		}
		return nil, objectInfo{}, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, objectInfo{}, err
	}
	return f, objectInfo{
		etag: fmt.Sprintf(`"%x-%x"`, st.ModTime().UnixNano(), st.Size()),
		size: uint64(st.Size()), // #nosec G115 -- file sizes are non-negative
	}, nil
}

func (s localSource) readRange(_ context.Context, key string, off, n int64, ifMatch string) ([]byte, objectInfo, error) {
	if off < 0 || n <= 0 {
		return nil, objectInfo{}, fmt.Errorf("bad range %d+%d", off, n)
	}
	f, info, err := s.open(key)
	if err != nil {
		return nil, objectInfo{}, err
	}
	defer f.Close()
	if ifMatch != "" && ifMatch != info.etag {
		return nil, objectInfo{}, errChanged
	}
	if uint64(off) >= info.size { // #nosec G115 -- off checked non-negative
		return nil, objectInfo{}, fmt.Errorf("range start %d is past the %d-byte file", off, info.size)
	}
	if rest := int64(info.size) - off; n > rest { // #nosec G115 -- size fits int64 (from FileInfo.Size)
		n = rest
	}
	b := make([]byte, n)
	read, err := f.ReadAt(b, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, objectInfo{}, err
	}
	return b[:read], info, nil
}

func (s localSource) readAll(_ context.Context, key, ifNoneMatch string) ([]byte, string, error) {
	f, info, err := s.open(key)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	if ifNoneMatch != "" && ifNoneMatch == info.etag {
		return nil, "", errNotModified
	}
	b, err := readCapped(f, maxObjectRead)
	return b, info.etag, err
}
