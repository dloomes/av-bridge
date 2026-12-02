package maps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

var (
	errNotFound    = errors.New("object not found")
	errChanged     = errors.New("object changed since it was read")
	errNotModified = errors.New("object not modified")
)

// objectSource reads the map files from S3 or a local directory.
type objectSource interface {
	// readRange returns up to n bytes of key from off (fewer at the end of
	// the object) and the object's ETag. With ifMatch set, a different
	// object yields errChanged.
	readRange(ctx context.Context, key string, off, n int64, ifMatch string) ([]byte, string, error)
	// readAll returns the whole object and its ETag; errNotModified when
	// its ETag is ifNoneMatch.
	readAll(ctx context.Context, key, ifNoneMatch string) ([]byte, string, error)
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

func (s *s3Source) get(ctx context.Context, in *s3.GetObjectInput) ([]byte, string, error) {
	in.Bucket = aws.String(s.bucket)
	out, err := s.client.GetObject(ctx, in)
	if err != nil {
		return nil, "", mapS3Error(err)
	}
	defer out.Body.Close()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, "", err
	}
	return b, aws.ToString(out.ETag), nil
}

func (s *s3Source) readRange(ctx context.Context, key string, off, n int64, ifMatch string) ([]byte, string, error) {
	in := &s3.GetObjectInput{Key: aws.String(key), Range: aws.String(fmt.Sprintf("bytes=%d-%d", off, off+n-1))}
	if ifMatch != "" {
		in.IfMatch = aws.String(ifMatch)
	}
	return s.get(ctx, in)
}

func (s *s3Source) readAll(ctx context.Context, key, ifNoneMatch string) ([]byte, string, error) {
	in := &s3.GetObjectInput{Key: aws.String(key)}
	if ifNoneMatch != "" {
		in.IfNoneMatch = aws.String(ifNoneMatch)
	}
	return s.get(ctx, in)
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

func (s localSource) open(key string) (*os.File, string, error) {
	f, err := os.Open(filepath.Join(s.dir, filepath.FromSlash(key))) // #nosec G304 -- key comes from server config, not the request
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf("%w: %v", errNotFound, err)
		}
		return nil, "", err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, "", err
	}
	return f, fmt.Sprintf(`"%x-%x"`, info.ModTime().UnixNano(), info.Size()), nil
}

func (s localSource) readRange(_ context.Context, key string, off, n int64, ifMatch string) ([]byte, string, error) {
	f, etag, err := s.open(key)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	if ifMatch != "" && ifMatch != etag {
		return nil, "", errChanged
	}
	b := make([]byte, n)
	read, err := f.ReadAt(b, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, "", err
	}
	return b[:read], etag, nil
}

func (s localSource) readAll(_ context.Context, key, ifNoneMatch string) ([]byte, string, error) {
	f, etag, err := s.open(key)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	if ifNoneMatch != "" && ifNoneMatch == etag {
		return nil, "", errNotModified
	}
	b, err := io.ReadAll(f)
	return b, etag, err
}
