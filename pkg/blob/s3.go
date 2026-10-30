package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Config configures an S3-compatible store.
type S3Config struct {
	// Endpoint is host:port as the application reaches the store.
	Endpoint string
	// PublicEndpoint is host:port as clients reach it, which is what a
	// pre-signed URL must name. In a cluster the two differ: the
	// application uses the service name, a browser or load generator uses an
	// ingress. Empty means the same as Endpoint.
	PublicEndpoint string
	AccessKey      string
	SecretKey      string
	Bucket         string
	Region         string
	UseSSL         bool
	// PublicUseSSL is the scheme of PublicEndpoint.
	PublicUseSSL bool
	// PublicBucket holds the objects under PublicPrefix, which everyone may
	// read, so that Bucket can stay private: Garage cannot make part of a
	// bucket public, only a whole one, through its website endpoint. Empty
	// keeps every object in Bucket.
	PublicBucket string
	// PublicBaseURL is where clients read public objects, e.g. Garage's
	// website endpoint for PublicBucket. Empty means path-style on
	// PublicEndpoint.
	PublicBaseURL string
}

// S3 is a Store backed by any S3-compatible service; Garage in the cluster.
// Objects under PublicPrefix live in the public bucket, the rest in the
// private one, and every method picks the bucket from the key.
type S3 struct {
	core          *minio.Core
	signer        *minio.Client
	bucket        string
	publicBucket  string
	publicBaseURL string
}

// NewS3 connects to the store. It does not contact the service, so a store
// that is down surfaces on first use, not at startup.
func NewS3(cfg S3Config) (*S3, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("blob: s3 store needs a bucket")
	}
	if cfg.Region == "" {
		// Without a region minio-go asks the service for one before signing,
		// which turns every presign into a network call.
		cfg.Region = "us-east-1"
	}

	creds := credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, "")

	core, err := minio.NewCore(
		cfg.Endpoint,
		&minio.Options{Creds: creds, Secure: cfg.UseSSL, Region: cfg.Region},
	)
	if err != nil {
		return nil, fmt.Errorf("blob: s3 client: %w", err)
	}

	publicEndpoint, publicSSL := cfg.PublicEndpoint, cfg.PublicUseSSL
	if publicEndpoint == "" {
		publicEndpoint, publicSSL = cfg.Endpoint, cfg.UseSSL
	}

	// The signature covers the host, so URLs for clients are signed by a
	// client configured with the host they will use. Signing is local; this
	// client never sends a request.
	signer, err := minio.New(
		publicEndpoint,
		&minio.Options{Creds: creds, Secure: publicSSL, Region: cfg.Region},
	)
	if err != nil {
		return nil, fmt.Errorf("blob: s3 signer: %w", err)
	}

	publicBucket := cfg.PublicBucket
	if publicBucket == "" {
		publicBucket = cfg.Bucket
	}

	publicBaseURL := strings.TrimSuffix(cfg.PublicBaseURL, "/")
	if publicBaseURL == "" {
		scheme := "http"
		if publicSSL {
			scheme = "https"
		}
		publicBaseURL = scheme + "://" + publicEndpoint + "/" + publicBucket
	}

	return &S3{
		core:          core,
		signer:        signer,
		bucket:        cfg.Bucket,
		publicBucket:  publicBucket,
		publicBaseURL: publicBaseURL,
	}, nil
}

// bucketFor is the bucket that holds key.
func (s *S3) bucketFor(key string) string {
	if IsPublic(key) {
		return s.publicBucket
	}

	return s.bucket
}

// EnsureBucket creates the buckets if they do not exist, for development
// setups where nothing else provisions them. It does not make the public
// bucket readable; that is the service's own configuration.
func (s *S3) EnsureBucket(ctx context.Context) error {
	for _, bucket := range slices.Compact([]string{s.bucket, s.publicBucket}) {
		exists, err := s.core.BucketExists(ctx, bucket)
		if err != nil {
			return fmt.Errorf("blob: check bucket %s: %w", bucket, err)
		}
		if exists {
			continue
		}

		if err := s.core.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
			return fmt.Errorf("blob: create bucket %s: %w", bucket, err)
		}
	}

	return nil
}

func s3Error(err error) error {
	if err == nil {
		return nil
	}

	switch minio.ToErrorResponse(err).Code {
	case "NoSuchKey", "NoSuchUpload", "NotFound":
		return fmt.Errorf("%w: %s", ErrNotFound, err.Error())
	}

	return fmt.Errorf("blob: %w", err)
}

func toObject(info minio.ObjectInfo) Object {
	return Object{
		Key:          info.Key,
		Size:         info.Size,
		ContentType:  info.ContentType,
		ETag:         strings.Trim(info.ETag, `"`),
		LastModified: info.LastModified,
		Metadata:     info.UserMetadata,
	}
}

// Put writes an object.
func (s *S3) Put(ctx context.Context, key string, r io.Reader, opts PutOptions) (Object, error) {
	size := opts.Size
	if size == 0 {
		size = -1
	}

	info, err := s.core.Client.PutObject(
		ctx,
		s.bucketFor(key),
		key,
		r,
		size,
		minio.PutObjectOptions{
			ContentType:  opts.ContentType,
			UserMetadata: opts.Metadata,
		},
	)
	if err != nil {
		return Object{}, s3Error(err)
	}

	return Object{
		Key:          key,
		Size:         info.Size,
		ContentType:  opts.ContentType,
		ETag:         strings.Trim(info.ETag, `"`),
		LastModified: info.LastModified,
		Metadata:     opts.Metadata,
	}, nil
}

// Get opens an object for reading.
func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, Object, error) {
	obj, err := s.core.Client.GetObject(ctx, s.bucketFor(key), key, minio.GetObjectOptions{})
	if err != nil {
		return nil, Object{}, s3Error(err)
	}

	// GetObject is lazy; Stat is what reports a missing key.
	info, err := obj.Stat()
	if err != nil {
		_ = obj.Close()
		return nil, Object{}, s3Error(err)
	}

	return obj, toObject(info), nil
}

// GetRange reads length bytes from offset. A negative length reads to the
// end.
func (s *S3) GetRange(
	ctx context.Context,
	key string,
	offset, length int64,
) (io.ReadCloser, error) {
	opts := minio.GetObjectOptions{}

	var err error
	if length < 0 {
		err = opts.SetRange(offset, 0)
	} else {
		err = opts.SetRange(offset, offset+length-1)
	}
	if err != nil {
		return nil, fmt.Errorf("blob: range: %w", err)
	}

	body, _, _, err := s.core.GetObject(ctx, s.bucketFor(key), key, opts)
	if err != nil {
		return nil, s3Error(err)
	}

	return body, nil
}

// Stat describes an object.
func (s *S3) Stat(ctx context.Context, key string) (Object, error) {
	info, err := s.core.StatObject(ctx, s.bucketFor(key), key, minio.StatObjectOptions{})
	if err != nil {
		return Object{}, s3Error(err)
	}

	return toObject(info), nil
}

// Delete removes an object.
func (s *S3) Delete(ctx context.Context, key string) error {
	return s3Error(s.core.RemoveObject(ctx, s.bucketFor(key), key, minio.RemoveObjectOptions{}))
}

// listBuckets are the buckets that can hold keys under prefix: one, unless
// prefix is shorter than PublicPrefix and the store has two.
func (s *S3) listBuckets(prefix string) []string {
	switch {
	case s.publicBucket == s.bucket:
		return []string{s.bucket}
	case IsPublic(prefix):
		return []string{s.publicBucket}
	case strings.HasPrefix(PublicPrefix, prefix):
		return []string{s.bucket, s.publicBucket}
	default:
		return []string{s.bucket}
	}
}

// List yields every object under prefix.
func (s *S3) List(ctx context.Context, prefix string) iter.Seq2[Object, error] {
	return func(yield func(Object, error) bool) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		for _, bucket := range s.listBuckets(prefix) {
			for info := range s.core.Client.ListObjects(ctx, bucket, minio.ListObjectsOptions{
				Prefix:    prefix,
				Recursive: true,
			}) {
				if info.Err != nil {
					yield(Object{}, s3Error(info.Err))
					return
				}
				// A stray object in the wrong bucket is not one the store
				// could read back by key.
				if bucket != s.bucketFor(info.Key) {
					continue
				}
				if !yield(toObject(info), nil) {
					return
				}
			}
		}
	}
}

// Presign issues a URL a client may use directly.
func (s *S3) Presign(
	ctx context.Context,
	key string,
	op Operation,
	ttl time.Duration,
) (string, error) {
	u, err := s.signer.Presign(ctx, string(op), s.bucketFor(key), key, ttl, url.Values{})
	if err != nil {
		return "", s3Error(err)
	}

	return u.String(), nil
}

// PresignPut issues a PUT URL with Content-Type among its signed headers,
// so S3 refuses the request unless the client sends exactly that type.
func (s *S3) PresignPut(
	ctx context.Context,
	key, contentType string,
	ttl time.Duration,
) (string, error) {
	var headers http.Header
	if contentType != "" {
		headers = http.Header{"Content-Type": {contentType}}
	}

	u, err := s.signer.PresignHeader(
		ctx,
		http.MethodPut,
		s.bucketFor(key),
		key,
		ttl,
		url.Values{},
		headers,
	)
	if err != nil {
		return "", s3Error(err)
	}

	return u.String(), nil
}

// CreateMultipart begins a multipart upload.
func (s *S3) CreateMultipart(ctx context.Context, key string, opts PutOptions) (UploadID, error) {
	id, err := s.core.NewMultipartUpload(ctx, s.bucketFor(key), key, minio.PutObjectOptions{
		ContentType:  opts.ContentType,
		UserMetadata: opts.Metadata,
	})
	if err != nil {
		return "", s3Error(err)
	}

	return UploadID(id), nil
}

// PutPart uploads one part through the application. Clients use
// PresignPart instead; this exists for tests and server-side copies.
func (s *S3) PutPart(
	ctx context.Context,
	key string,
	id UploadID,
	part int,
	r io.Reader,
) (Part, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return Part{}, fmt.Errorf("blob: read part: %w", err)
	}

	p, err := s.core.PutObjectPart(ctx, s.bucketFor(key), key, string(id), part,
		bytes.NewReader(data), int64(len(data)), minio.PutObjectPartOptions{})
	if err != nil {
		return Part{}, s3Error(err)
	}

	return Part{Number: p.PartNumber, ETag: strings.Trim(p.ETag, `"`), Size: p.Size}, nil
}

// PresignPart issues a URL the client PUTs one part to.
func (s *S3) PresignPart(
	ctx context.Context,
	key string,
	id UploadID,
	part int,
	ttl time.Duration,
) (string, error) {
	params := url.Values{}
	params.Set("partNumber", strconv.Itoa(part))
	params.Set("uploadId", string(id))

	u, err := s.signer.Presign(ctx, http.MethodPut, s.bucketFor(key), key, ttl, params)
	if err != nil {
		return "", s3Error(err)
	}

	return u.String(), nil
}

// ListParts reports the parts that have landed.
func (s *S3) ListParts(ctx context.Context, key string, id UploadID) ([]Part, error) {
	var (
		parts  []Part
		marker int
	)

	for {
		res, err := s.core.ListObjectParts(ctx, s.bucketFor(key), key, string(id), marker, 1000)
		if err != nil {
			return nil, s3Error(err)
		}

		for _, p := range res.ObjectParts {
			parts = append(
				parts,
				Part{Number: p.PartNumber, ETag: strings.Trim(p.ETag, `"`), Size: p.Size},
			)
		}

		if !res.IsTruncated {
			return parts, nil
		}
		marker = res.NextPartNumberMarker
	}
}

// CompleteMultipart assembles the parts into the object.
func (s *S3) CompleteMultipart(
	ctx context.Context,
	key string,
	id UploadID,
	parts []Part,
) (Object, error) {
	complete := make([]minio.CompletePart, len(parts))
	for i, p := range parts {
		complete[i] = minio.CompletePart{PartNumber: p.Number, ETag: p.ETag}
	}

	if _, err := s.core.CompleteMultipartUpload(
		ctx,
		s.bucketFor(key),
		key,
		string(id),
		complete,
		minio.PutObjectOptions{},
	); err != nil {
		return Object{}, s3Error(err)
	}

	return s.Stat(ctx, key)
}

// AbortMultipart discards an upload's parts.
func (s *S3) AbortMultipart(ctx context.Context, key string, id UploadID) error {
	return s3Error(s.core.AbortMultipartUpload(ctx, s.bucketFor(key), key, string(id)))
}

// PublicURL is the unsigned URL of an object under PublicPrefix.
func (s *S3) PublicURL(key string) string {
	return s.publicBaseURL + "/" + key
}
