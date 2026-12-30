package probe

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/stats"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

const mib = 1 << 20

// partSize is the part size Materialize uploads with.
const partSize = 8 * mib

type S3URL struct{ Bucket, Prefix, Endpoint, Region, AccessKey, SecretKey string }

// ParseS3URL reads the same URL form Materialize takes:
// s3://key:secret@bucket/prefix?endpoint=...&region=...
func ParseS3URL(raw string) (*S3URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("the object store URL cannot be parsed; check that special characters in the key and secret are URL-encoded")
	}
	if u.Scheme != "s3" {
		return nil, errors.New("the object store URL must start with s3://")
	}
	o := &S3URL{Bucket: u.Host, Prefix: strings.Trim(u.Path, "/"), Endpoint: u.Query().Get("endpoint"), Region: u.Query().Get("region")}
	if u.User != nil {
		o.AccessKey = u.User.Username()
		o.SecretKey, _ = u.User.Password()
	}
	if o.Bucket == "" {
		return nil, errors.New("the object store URL has no bucket")
	}
	if o.AccessKey == "" || o.SecretKey == "" {
		return nil, errors.New("the object store URL has no access key and secret")
	}
	if o.Endpoint == "" {
		return nil, errors.New("the object store URL has no endpoint")
	}
	if e, err := url.Parse(o.Endpoint); err != nil || e.Hostname() == "" || (e.Scheme != "http" && e.Scheme != "https") {
		return nil, errors.New("the object store endpoint must be a URL-encoded http:// or https:// address")
	}
	if o.Region == "" {
		return nil, errors.New("the object store URL has no region")
	}
	return o, nil
}

func (o *S3URL) hostPort() (string, string) {
	e, _ := url.Parse(o.Endpoint)
	p := e.Port()
	if p == "" {
		p = map[string]string{"http": "80", "https": "443"}[e.Scheme]
	}
	return e.Hostname(), p
}

func (o *S3URL) key(parts ...string) string {
	return strings.TrimPrefix(strings.Join(append([]string{o.Prefix}, parts...), "/"), "/")
}

func s3Client(s *Secrets, o *S3URL, access, secret string) (*s3.Client, error) {
	pool, err := s.roots()
	if err != nil {
		return nil, err
	}
	return s3.New(s3.Options{
		Region:       o.Region,
		BaseEndpoint: aws.String(o.Endpoint),
		UsePathStyle: true, // as Materialize does when an endpoint is set
		Credentials:  credentials.NewStaticCredentialsProvider(access, secret, ""),
		// Retries would hide errors and slow calls, so the tests do their own.
		Retryer: aws.NopRetryer{},
		HTTPClient: &http.Client{Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			MaxIdleConnsPerHost: 256, IdleConnTimeout: 90 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		}},
	}), nil
}

// ReachS3 checks name lookup, TCP, TLS and login, in that order.
func ReachS3(ctx context.Context, s *Secrets) Reach {
	r := Reach{}
	o, err := ParseS3URL(s.ObjectStoreURL)
	if err != nil {
		r.fail("url", err)
		return r
	}
	r.Host, r.Port = o.hostPort()
	c, stage, err := dial(r.Host, r.Port)
	if err != nil {
		r.fail(stage, err)
		return r
	}
	defer c.Close()
	if strings.HasPrefix(o.Endpoint, "https:") {
		pool, err := s.roots()
		if err != nil {
			r.fail("tls", err)
			return r
		}
		tc := tls.Client(c, &tls.Config{ServerName: r.Host, RootCAs: pool, MinVersion: tls.VersionTLS12})
		hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := tc.HandshakeContext(hctx); err != nil {
			r.fail("tls", err)
			return r
		}
		cs := tc.ConnectionState()
		r.cert(&cs)
		r.Verified = true
	}
	cl, err := s3Client(s, o, o.AccessKey, o.SecretKey)
	if err != nil {
		r.fail("tls", err)
		return r
	}
	if _, err := cl.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &o.Bucket, Prefix: aws.String(o.key("")), MaxKeys: aws.Int32(1)}); err != nil {
		r.fail("login", err)
		return r
	}
	r.OK = true
	return r
}

type S3Step struct {
	Name  string `json:"name"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type LifecycleRule struct {
	ID              string `json:"id"`
	ExpiresCurrent  bool   `json:"expiresCurrent"`
	MovesCurrent    bool   `json:"movesCurrent"`
	NoncurrentDays  int    `json:"noncurrentDays"`
	AbortUploadDays int    `json:"abortUploadDays"`
}

type S3Result struct {
	Reach             Reach           `json:"reach"`
	HeldKeys          int             `json:"heldKeys"`
	ExampleKey        string          `json:"exampleKey,omitempty"`
	ListError         string          `json:"listError,omitempty"`
	Steps             []S3Step        `json:"steps"`
	PartsCountMissing bool            `json:"partsCountMissing"`
	VersioningStatus  string          `json:"versioningStatus"`
	VersioningError   string          `json:"versioningError,omitempty"`
	RestoreTested     bool            `json:"restoreTested"`
	RestoreError      string          `json:"restoreError,omitempty"`
	LifecycleRead     bool            `json:"lifecycleRead"`
	LifecycleError    string          `json:"lifecycleError,omitempty"`
	Lifecycle         []LifecycleRule `json:"lifecycle"`
	RTT               stats.Summary   `json:"rtt"`
	Put               stats.Summary   `json:"put"`
	Get               stats.Summary   `json:"get"`
	Delete            stats.Summary   `json:"delete"`
	Calls             uint64          `json:"calls"`
	FailedAttempts    uint64          `json:"failedAttempts"`
	FailedCalls       uint64          `json:"failedCalls"`
	FirstFailure      string          `json:"firstFailure,omitempty"`
	Seconds           float64         `json:"seconds"`
	Complete          bool            `json:"complete"`
	Capped            bool            `json:"capped"` // stopped at the limit on written data
	WrittenBytes      int64           `json:"writtenBytes"`
	Error             string          `json:"error,omitempty"`
	CleanupError      string          `json:"cleanupError,omitempty"`

	keepsVersions bool // it does, or that could not be ruled out
}

type s3Run struct {
	c       *s3.Client
	restore *s3.Client // nil when no restore credentials were given
	o       *S3URL
	bucket  *string
	scratch string
	written atomic.Int64
	random  []byte
}

func newS3Run(s *Secrets, spec Spec, sub string) (*s3Run, error) {
	o, err := ParseS3URL(s.ObjectStoreURL)
	if err != nil {
		return nil, err
	}
	r := &s3Run{o: o, bucket: &o.Bucket, scratch: o.key(ScratchPrefix+spec.RunID, sub) + "/"}
	if r.c, err = s3Client(s, o, o.AccessKey, o.SecretKey); err != nil {
		return nil, err
	}
	if s.RestoreAccessKeyID != "" && s.RestoreSecretAccessKey != "" {
		if r.restore, err = s3Client(s, o, s.RestoreAccessKeyID, s.RestoreSecretAccessKey); err != nil {
			return nil, err
		}
	}
	r.random = make([]byte, 72*mib)
	rand.Read(r.random)
	return r, nil
}

// data returns n bytes that differ from one call to the next, so a store
// that deduplicates or compresses gets no shortcut.
func (r *s3Run) data(n int) []byte {
	off := mrand.IntN(len(r.random) - n + 1)
	return r.random[off : off+n]
}

func (r *s3Run) put(ctx context.Context, key string, b []byte) error {
	_, err := r.c.PutObject(ctx, &s3.PutObjectInput{Bucket: r.bucket, Key: &key, Body: bytes.NewReader(b)})
	if err == nil {
		r.written.Add(int64(len(b)))
	}
	return err
}

func (r *s3Run) get(ctx context.Context, key string) ([]byte, error) {
	out, err := r.c.GetObject(ctx, &s3.GetObjectInput{Bucket: r.bucket, Key: &key})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

func (r *s3Run) del(ctx context.Context, key string) error {
	_, err := r.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: r.bucket, Key: &key})
	return err
}

func (r *s3Run) multipart(ctx context.Context, key string, b []byte, parallel int) error {
	mp, err := r.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: r.bucket, Key: &key})
	if err != nil {
		return fmt.Errorf("starting a multipart upload: %w", err)
	}
	n := (len(b) + partSize - 1) / partSize
	parts := make([]types.CompletedPart, n)
	errs := make([]error, n)
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			body := b[i*partSize : min((i+1)*partSize, len(b))]
			out, err := r.c.UploadPart(ctx, &s3.UploadPartInput{Bucket: r.bucket, Key: &key, UploadId: mp.UploadId, PartNumber: aws.Int32(int32(i + 1)), Body: bytes.NewReader(body)})
			if err != nil {
				errs[i] = fmt.Errorf("uploading part %d: %w", i+1, err)
				return
			}
			r.written.Add(int64(len(body)))
			parts[i] = types.CompletedPart{ETag: out.ETag, PartNumber: aws.Int32(int32(i + 1)), ChecksumCRC32: out.ChecksumCRC32}
		}()
	}
	wg.Wait()
	err = errors.Join(errs...)
	if err == nil {
		if _, err = r.c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: r.bucket, Key: &key, UploadId: mp.UploadId,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}}); err != nil {
			err = fmt.Errorf("completing a multipart upload: %w", err)
		}
	}
	if err != nil {
		actx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		r.c.AbortMultipartUpload(actx, &s3.AbortMultipartUploadInput{Bucket: r.bucket, Key: &key, UploadId: mp.UploadId})
	}
	return err
}

func (r *s3Run) list(ctx context.Context, prefix string, page int32) (keys []string, err error) {
	var tok *string
	for {
		out, err := r.c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: r.bucket, Prefix: &prefix, MaxKeys: &page, ContinuationToken: tok})
		if err != nil {
			return nil, err
		}
		if int32(len(out.Contents)) > page {
			return nil, fmt.Errorf("a page held %d keys when at most %d were asked for", len(out.Contents), page)
		}
		for _, o := range out.Contents {
			if o.Size == nil {
				return nil, errors.New("a listed object has no size")
			}
			keys = append(keys, aws.ToString(o.Key))
		}
		if tok = out.NextContinuationToken; tok == nil {
			return keys, nil
		}
	}
}

func same(want, got []byte) error {
	if sha256.Sum256(want) != sha256.Sum256(got) {
		return fmt.Errorf("read back %d bytes that differ from the %d written", len(got), len(want))
	}
	return nil
}

func isCode(err error, codes ...string) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		for _, c := range codes {
			if ae.ErrorCode() == c {
				return true
			}
		}
	}
	return false
}

// RunS3 checks behaviour, settings, latency and errors. Everything it writes
// is under one scratch prefix, which it removes afterwards.
func RunS3(ctx context.Context, s *Secrets, spec Spec, logf func(string, ...any)) (res S3Result) {
	res.Reach = ReachS3(ctx, s)
	if !res.Reach.OK {
		return
	}
	r, err := newS3Run(s, spec, "calls")
	if err != nil {
		res.Error = err.Error()
		return
	}
	defer func() {
		res.WrittenBytes = r.written.Load()
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := r.clean(cctx, r.scratch); err != nil {
			res.CleanupError = err.Error()
		}
	}()

	res.held(ctx, r)
	res.rtt(ctx, r)
	logf("object store: checking each S3 call Materialize makes")
	res.behaviour(ctx, r)
	res.settings(ctx, r)
	for _, st := range res.Steps {
		if !st.OK && st.Name == "write, read, look up and delete one object" {
			res.Error = "basic calls failed, so speed was not measured"
			return
		}
	}
	if !spec.S3Run.LeaveOldVersions && res.keepsVersions {
		// Find out with a few small objects, not after writing gigabytes.
		if err := r.clean(ctx, r.scratch); err != nil {
			res.Error = "the load tests were skipped, because the bucket keeps old versions and the ones these tests leave could not be removed: " + err.Error() +
				". Supply restore credentials that may delete old versions, or set run.objectStorage.leaveOldVersions to true to leave them to the lifecycle rules"
			return
		}
	}
	logf("object store: measuring latency and errors for %d seconds", spec.S3Run.DurationSeconds)
	res.latency(ctx, r, spec)
	return
}

func (res *S3Result) held(ctx context.Context, r *s3Run) {
	prefix := r.o.key("")
	var tok *string
	for {
		out, err := r.c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: r.bucket, Prefix: &prefix, ContinuationToken: tok})
		if err != nil {
			res.ListError = err.Error()
			return
		}
		for _, o := range out.Contents {
			if k := aws.ToString(o.Key); !strings.HasPrefix(k, r.o.key(ScratchPrefix)) {
				res.HeldKeys++
				res.ExampleKey = k
			}
		}
		if tok = out.NextContinuationToken; tok == nil || res.HeldKeys > 0 {
			return
		}
	}
}

func (res *S3Result) rtt(ctx context.Context, r *s3Run) {
	host, port := r.o.hostPort()
	h := &stats.Hist{}
	// Look the name up once: the distance to the store is what counts here,
	// and in a pod one lookup can take longer than the round trip.
	ips, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return
	}
	for i := 0; i < 100 && ctx.Err() == nil; i++ {
		t := time.Now()
		c, err := net.DialTimeout("tcp", net.JoinHostPort(ips[0], port), 10*time.Second)
		if err != nil {
			continue
		}
		h.Add(time.Since(t))
		c.Close()
		time.Sleep(5 * time.Millisecond)
	}
	res.RTT = h.Summary()
}

func (res *S3Result) behaviour(ctx context.Context, r *s3Run) {
	do := func(name string, f func(context.Context) error) {
		sctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		st := S3Step{Name: name, OK: true}
		if err := f(sctx); err != nil {
			st.OK, st.Error = false, err.Error()
		}
		res.Steps = append(res.Steps, st)
	}
	do("write, read, look up and delete one object", func(ctx context.Context) error {
		k, b := r.scratch+"single", r.data(100_000)
		if err := r.put(ctx, k, b); err != nil {
			return err
		}
		got, err := r.get(ctx, k)
		if err != nil {
			return err
		}
		if err := same(b, got); err != nil {
			return err
		}
		h, err := r.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: r.bucket, Key: &k})
		if err != nil {
			return err
		}
		if aws.ToInt64(h.ContentLength) != int64(len(b)) {
			return fmt.Errorf("looking up a %d byte object reported %d bytes", len(b), aws.ToInt64(h.ContentLength))
		}
		if err := r.del(ctx, k); err != nil {
			return err
		}
		if _, err := r.get(ctx, k); err == nil {
			return errors.New("a deleted object could still be read")
		} else if !isCode(err, "NoSuchKey", "NotFound") {
			return fmt.Errorf("reading a deleted object should give NoSuchKey: %w", err)
		}
		// Materialize deletes keys that may already be gone.
		if err := r.del(ctx, k); err != nil {
			return fmt.Errorf("deleting a missing object must succeed: %w", err)
		}
		return nil
	})
	k, b := r.scratch+"multipart", r.data(2*partSize+mib+123)
	uploaded := false
	do("multipart upload in 8 MiB parts", func(ctx context.Context) error {
		if err := r.multipart(ctx, k, b, 3); err != nil {
			return err
		}
		got, err := r.get(ctx, k)
		if err != nil {
			return err
		}
		uploaded = true
		return same(b, got)
	})
	part := func(ctx context.Context, num *int32, rng *string, from, to int) error {
		out, err := r.c.GetObject(ctx, &s3.GetObjectInput{Bucket: r.bucket, Key: &k, PartNumber: num, Range: rng})
		if err != nil {
			return err
		}
		defer out.Body.Close()
		got, err := io.ReadAll(out.Body)
		if err != nil {
			return err
		}
		want := fmt.Sprintf("bytes %d-%d/%d", from, to-1, len(b))
		if cr := aws.ToString(out.ContentRange); cr != want {
			return fmt.Errorf("Content-Range was %q, expected %q", cr, want)
		}
		if num != nil && out.PartsCount == nil {
			res.PartsCountMissing = true
		} else if num != nil && *out.PartsCount != 3 {
			return fmt.Errorf("reported %d parts, expected 3", *out.PartsCount)
		}
		return same(b[from:to], got)
	}
	do("read by part number", func(ctx context.Context) error {
		if !uploaded {
			return errors.New("not possible: the multipart upload failed")
		}
		for i := range 3 {
			if err := part(ctx, aws.Int32(int32(i+1)), nil, i*partSize, min((i+1)*partSize, len(b))); err != nil {
				return fmt.Errorf("part %d: %w", i+1, err)
			}
		}
		return nil
	})
	do("read by byte range", func(ctx context.Context) error {
		if !uploaded {
			return errors.New("not possible: the multipart upload failed")
		}
		from, to := partSize-1000, partSize+5000
		return part(ctx, nil, aws.String("bytes="+strconv.Itoa(from)+"-"+strconv.Itoa(to-1)), from, to)
	})
	do("paged listing, right after writes and deletes", func(ctx context.Context) error {
		dir := r.scratch + "list/"
		var want []string
		for i := range 7 {
			key := fmt.Sprintf("%s%d", dir, i)
			if err := r.put(ctx, key, r.data(10)); err != nil {
				return err
			}
			want = append(want, key)
		}
		cmp := func(when string, want []string) error {
			got, err := r.list(ctx, dir, 3)
			if err != nil {
				return err
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				return fmt.Errorf("%s: listing returned %d keys, expected %d in order", when, len(got), len(want))
			}
			return nil
		}
		if err := cmp("right after writing", want); err != nil {
			return err
		}
		if err := r.del(ctx, want[3]); err != nil {
			return err
		}
		return cmp("right after deleting", append(append([]string{}, want[:3]...), want[4:]...))
	})
}

func (res *S3Result) settings(ctx context.Context, r *s3Run) {
	v, err := r.c.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: r.bucket})
	if err != nil && r.restore != nil {
		v, err = r.restore.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: r.bucket})
	}
	if err != nil {
		res.VersioningError = err.Error()
		res.keepsVersions = !isCode(err, "NotImplemented", "MethodNotAllowed")
	} else if res.VersioningStatus = string(v.Status); v.Status == "" {
		res.VersioningStatus = "Off"
	}
	res.keepsVersions = res.keepsVersions || res.VersioningStatus == "Enabled"
	if r.restore != nil {
		if err := r.restoreTest(ctx); err != nil {
			res.RestoreError = err.Error()
		} else {
			res.RestoreTested = true
		}
	}

	lc, err := r.c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: r.bucket})
	if err != nil && !isCode(err, "NoSuchLifecycleConfiguration") && r.restore != nil {
		lc, err = r.restore.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: r.bucket})
	}
	switch {
	case isCode(err, "NoSuchLifecycleConfiguration"):
		res.LifecycleRead = true
	case err != nil:
		res.LifecycleError = err.Error()
	default:
		res.LifecycleRead = true
		for _, ru := range lc.Rules {
			if ru.Status == types.ExpirationStatusEnabled && r.overlaps(rulePrefix(ru)) {
				res.Lifecycle = append(res.Lifecycle, simplify(ru))
			}
		}
	}
}

func rulePrefix(ru types.LifecycleRule) string {
	if f := ru.Filter; f != nil {
		if f.And != nil {
			return aws.ToString(f.And.Prefix)
		}
		return aws.ToString(f.Prefix)
	}
	//lint:ignore SA1019 older stores still answer with the old field
	return aws.ToString(ru.Prefix)
}

func (r *s3Run) overlaps(p string) bool {
	mine := r.o.key("")
	return strings.HasPrefix(mine, p) || strings.HasPrefix(p, mine)
}

func simplify(ru types.LifecycleRule) LifecycleRule {
	o := LifecycleRule{ID: aws.ToString(ru.ID), MovesCurrent: len(ru.Transitions) > 0}
	if e := ru.Expiration; e != nil {
		o.ExpiresCurrent = aws.ToInt32(e.Days) > 0 || e.Date != nil
	}
	if e := ru.NoncurrentVersionExpiration; e != nil {
		o.NoncurrentDays = int(aws.ToInt32(e.NoncurrentDays))
	}
	if a := ru.AbortIncompleteMultipartUpload; a != nil {
		o.AbortUploadDays = int(aws.ToInt32(a.DaysAfterInitiation))
	}
	return o
}

// restoreTest deletes an object and brings it back the way Materialize's
// restore does: list versions, then remove the newest delete marker.
func (r *s3Run) restoreTest(ctx context.Context) error {
	k, b := r.scratch+"restore", r.data(5000)
	if err := r.put(ctx, k, b); err != nil {
		return err
	}
	if err := r.del(ctx, k); err != nil {
		return err
	}
	out, err := r.restore.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: r.bucket, Prefix: &k, MaxKeys: aws.Int32(1)})
	if err != nil {
		return fmt.Errorf("listing old versions: %w", err)
	}
	var marker *string
	for _, m := range out.DeleteMarkers {
		if aws.ToString(m.Key) == k && aws.ToBool(m.IsLatest) {
			marker = m.VersionId
		}
	}
	if marker == nil {
		return errors.New("no delete marker was listed first for a deleted object")
	}
	del, err := r.restore.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: r.bucket, Key: &k, VersionId: marker})
	if err != nil {
		return fmt.Errorf("removing a delete marker: %w", err)
	}
	if !aws.ToBool(del.DeleteMarker) {
		return errors.New("removing a delete marker did not return the x-amz-delete-marker header, which Materialize's restore requires")
	}
	got, err := r.get(ctx, k)
	if err != nil {
		return fmt.Errorf("reading the restored object: %w", err)
	}
	return same(b, got)
}

func (res *S3Result) latency(ctx context.Context, r *s3Run, spec Spec) {
	run := spec.S3Run
	put, get, del := &stats.Hist{}, &stats.Hist{}, &stats.Hist{}
	var calls, badTries, failed atomic.Uint64
	var once sync.Once
	call := func(h *stats.Hist, f func(context.Context) error) bool {
		calls.Add(1)
		for try := 0; ; try++ {
			actx, cancel := context.WithTimeout(ctx, 60*time.Second)
			t := time.Now()
			err := f(actx)
			el := time.Since(t)
			cancel()
			if ctx.Err() != nil {
				return false
			}
			h.Add(el)
			if err == nil {
				return true
			}
			badTries.Add(1)
			once.Do(func() { res.FirstFailure = err.Error() })
			if try >= spec.S3Retries {
				failed.Add(1)
				return false
			}
			time.Sleep(time.Duration(50<<min(try, 5)) * time.Millisecond)
		}
	}
	size := run.ObjectMiB * mib
	budget := int64(run.MaxWriteGiB * float64(1<<30) / 2)
	start := time.Now()
	d := time.Duration(run.DurationSeconds) * time.Second
	// Each phase runs `concurrency` calls at once, all of the same kind.
	all := func(f func(i int)) {
		var wg sync.WaitGroup
		for i := range run.Concurrency {
			wg.Add(1)
			go func() { defer wg.Done(); f(i) }()
		}
		wg.Wait()
	}
load:
	for burst := 0; ctx.Err() == nil && (burst == 0 || time.Since(start) < d); burst++ {
		for round := 0; round < run.BurstRounds; round++ {
			if r.written.Load() >= budget && calls.Load() > 0 {
				res.Capped = true
				break load // waiting out the time would make a short test look like a full one
			}
			ok := make([]bool, run.Concurrency)
			key := func(i int) string { return fmt.Sprintf("%slatency/%d-%d-%d", r.scratch, burst, round, i) }
			all(func(i int) {
				b := r.data(size)
				ok[i] = call(put, func(c context.Context) error { return r.put(c, key(i), b) })
			})
			all(func(i int) {
				if ok[i] {
					call(get, func(c context.Context) error {
						b, err := r.get(c, key(i))
						if err == nil && len(b) != size {
							err = fmt.Errorf("read %d of %d bytes", len(b), size)
						}
						return err
					})
				}
			})
			all(func(i int) { call(del, func(c context.Context) error { return r.del(c, key(i)) }) })
		}
		next := time.Duration(burst+1) * time.Duration(run.BurstIntervalSeconds) * time.Second
		select {
		case <-ctx.Done():
		case <-time.After(min(max(0, next-time.Since(start)), max(0, d-time.Since(start)))):
		}
	}
	res.Put, res.Get, res.Delete = put.Summary(), get.Summary(), del.Summary()
	res.Calls, res.FailedAttempts, res.FailedCalls = calls.Load(), badTries.Load(), failed.Load()
	res.Seconds, res.Complete = time.Since(start).Seconds(), ctx.Err() == nil
}

// clean removes everything under prefix, old versions included where the
// credentials allow it.
func (r *s3Run) clean(ctx context.Context, prefix string) error {
	keys, err := r.list(ctx, prefix, 1000)
	if err != nil {
		return err
	}
	parallel(keys, func(k string) { r.del(ctx, k) })

	cl := r.c
	if r.restore != nil {
		cl = r.restore
	}
	var left atomic.Int64
	var lastErr atomic.Value
	for pass := 0; pass < 1000; pass++ {
		out, err := cl.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: r.bucket, Prefix: &prefix})
		if err != nil && cl != r.c { // the restore key does not work, the main one might
			cl = r.c
			out, err = cl.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: r.bucket, Prefix: &prefix})
		}
		if err != nil {
			if keys, lerr := r.list(ctx, prefix, 1000); lerr != nil || len(keys) > 0 {
				return fmt.Errorf("objects under %s could not all be removed", prefix)
			}
			return fmt.Errorf("current objects were removed, but old versions under %s could not be listed (%w); lifecycle rules or an administrator must remove them", prefix, err)
		}
		var ids [][2]string
		for _, v := range out.Versions {
			ids = append(ids, [2]string{aws.ToString(v.Key), aws.ToString(v.VersionId)})
		}
		for _, v := range out.DeleteMarkers {
			ids = append(ids, [2]string{aws.ToString(v.Key), aws.ToString(v.VersionId)})
		}
		if len(ids) == 0 {
			return nil
		}
		left.Store(0)
		parallel(ids, func(id [2]string) {
			if _, err := cl.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: r.bucket, Key: &id[0], VersionId: &id[1]}); err != nil {
				left.Add(1)
				lastErr.Store(err.Error())
			}
		})
		if left.Load() > 0 {
			return fmt.Errorf("old versions under %s remain because they could not be deleted (%v); lifecycle rules or an administrator must remove them", prefix, lastErr.Load())
		}
	}
	return errors.New("gave up removing old versions under " + prefix)
}

func parallel[T any](items []T, f func(T)) {
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for _, it := range items {
		sem <- struct{}{}
		wg.Add(1)
		go func() { defer func() { <-sem; wg.Done() }(); f(it) }()
	}
	wg.Wait()
}

type ThroughputResult struct {
	WriteMiBps   float64 `json:"writeMiBps"`
	ReadMiBps    float64 `json:"readMiBps"`
	WriteSeconds float64 `json:"writeSeconds"`
	WriteCalls   uint64  `json:"writeCalls"` // one for each object
	WriteErrors  uint64  `json:"writeErrors"`
	ReadCalls    uint64  `json:"readCalls"`
	ReadErrors   uint64  `json:"readErrors"`
	FirstError   string  `json:"firstError,omitempty"`
	WrittenBytes int64   `json:"writtenBytes"`
	WriteCapped  bool    `json:"writeCapped"`
	Late         bool    `json:"late"`
	Complete     bool    `json:"complete"`
	Error        string  `json:"error,omitempty"`
	CleanupError string  `json:"cleanupError,omitempty"`
}

// RunThroughput writes then reads large objects. Several pods run it at the
// same moment, so all of them start each phase at an agreed time.
func RunThroughput(ctx context.Context, s *Secrets, spec Spec, index, clients int, startAt time.Time, logf func(string, ...any)) (res ThroughputResult) {
	r, err := newS3Run(s, spec, fmt.Sprintf("throughput-%d", index))
	if err != nil {
		res.Error = err.Error()
		return
	}
	defer func() {
		res.WrittenBytes = r.written.Load()
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := r.clean(cctx, r.scratch); err != nil {
			res.CleanupError = err.Error()
		}
	}()
	run := spec.S3Run
	d := time.Duration(run.ThroughputSeconds) * time.Second
	budget := int64(run.MaxWriteGiB * float64(1<<30) / 2 / float64(clients))
	const perObject = 4
	workers := int(math.Ceil(float64(run.ThroughputConcurrency) / perObject))
	type obj struct {
		key  string
		size int
	}
	var mu sync.Mutex
	var objs []obj
	var writes, writeErrs, reads, readErrs atomic.Uint64
	var once sync.Once
	// note counts an error, unless it only came from the phase being over.
	note := func(ctx context.Context, n *atomic.Uint64, err error) {
		if ctx.Err() == nil {
			n.Add(1)
			once.Do(func() { res.FirstError = err.Error() })
		}
	}
	res.Late = time.Now().After(startAt)
	wait := func(t time.Time) {
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(t)):
		}
	}
	wait(startAt)
	logf("object store: writing large objects")
	t0 := time.Now()
	var reserved atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := w; ctx.Err() == nil && time.Since(t0) < d; i++ {
				size := run.ThroughputSizesMiB[i%len(run.ThroughputSizesMiB)] * mib
				if reserved.Add(int64(size)) > budget {
					mu.Lock()
					res.WriteCapped = true
					mu.Unlock()
					return
				}
				k := fmt.Sprintf("%s%d-%d", r.scratch, w, i)
				writes.Add(1)
				if err := r.multipart(ctx, k, r.data(size), perObject); err != nil {
					note(ctx, &writeErrs, err)
					time.Sleep(100 * time.Millisecond)
					continue
				}
				mu.Lock()
				objs = append(objs, obj{k, size})
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	res.WriteSeconds = time.Since(t0).Seconds()
	res.WriteMiBps = float64(r.written.Load()) / mib / res.WriteSeconds
	res.WriteCalls, res.WriteErrors = writes.Load(), writeErrs.Load()
	if len(objs) == 0 {
		res.Error = "no large object could be written: " + res.FirstError
		return
	}
	wait(startAt.Add(d + 15*time.Second))
	logf("object store: reading large objects")
	t0 = time.Now()
	var read atomic.Int64
	rctx, cancel := context.WithDeadline(ctx, t0.Add(d))
	defer cancel()
	for w := range run.ThroughputConcurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256<<10)
			for i := w; rctx.Err() == nil; i++ {
				o := objs[i%len(objs)]
				parts := (o.size + partSize - 1) / partSize
				out, err := r.c.GetObject(rctx, &s3.GetObjectInput{Bucket: r.bucket, Key: &o.key, PartNumber: aws.Int32(int32(mrand.IntN(parts) + 1))})
				if rctx.Err() == nil || err == nil {
					reads.Add(1)
				}
				if err != nil {
					note(rctx, &readErrs, err)
					time.Sleep(20 * time.Millisecond)
					continue
				}
				for {
					n, err := out.Body.Read(buf)
					read.Add(int64(n))
					if err != nil {
						if err != io.EOF {
							note(rctx, &readErrs, err)
						}
						break
					}
				}
				out.Body.Close()
			}
		}()
	}
	wg.Wait()
	res.ReadMiBps = float64(read.Load()) / mib / time.Since(t0).Seconds()
	res.ReadCalls, res.ReadErrors, res.Complete = reads.Load(), readErrs.Load(), ctx.Err() == nil
	return
}

// CleanS3 removes scratch objects left by earlier runs that were killed.
func CleanS3(ctx context.Context, s *Secrets) error {
	r, err := newS3Run(s, Spec{S3Run: config.S3Run{}}, "")
	if err != nil {
		return err
	}
	return r.clean(ctx, r.o.key(ScratchPrefix))
}
