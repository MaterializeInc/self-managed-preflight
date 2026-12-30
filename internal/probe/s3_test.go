package probe

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
)

type version struct {
	id     string
	marker bool
	data   []byte
}

// store is a small S3 server that keeps old versions.
type store struct {
	sync.Mutex
	objects     map[string][]version // newest last
	uploads     map[string]map[int][]byte
	next        int
	written     atomic.Int64
	keepOld     bool                                                     // refuse to delete old versions
	unversioned bool                                                     // keep only the newest version
	before      func(w http.ResponseWriter, r *http.Request) (stop bool) // may answer instead
}

func newStore(t *testing.T) (*store, *Secrets) {
	st := &store{objects: map[string][]version{}, uploads: map[string]map[int][]byte{}}
	srv := httptest.NewServer(st)
	t.Cleanup(srv.Close)
	return st, &Secrets{ObjectStoreURL: "s3://key:hunter2@bucket/mz?region=x&endpoint=" + url.QueryEscape(srv.URL)}
}

func refuse(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
}

func (st *store) add(key string, v version) {
	st.next++
	v.id = strconv.Itoa(st.next)
	if st.unversioned {
		if delete(st.objects, key); v.marker {
			return
		}
	}
	st.objects[key] = append(st.objects[key], v)
}

func (st *store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if st.before != nil && st.before(w, r) {
		return
	}
	st.Lock()
	defer st.Unlock()
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/bucket"), "/")
	q := r.URL.Query()
	if key == "" {
		st.bucket(w, r, q)
		return
	}
	switch r.Method {
	case "POST":
		if q.Has("uploads") {
			st.next++
			id := strconv.Itoa(st.next)
			st.uploads[id] = map[int][]byte{}
			fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
			return
		}
		parts := st.uploads[q.Get("uploadId")]
		var all []byte
		for i := 1; i <= len(parts); i++ {
			all = append(all, parts[i]...)
		}
		delete(st.uploads, q.Get("uploadId"))
		st.add(key, version{data: all})
		io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"x"</ETag></CompleteMultipartUploadResult>`)
	case "PUT":
		st.written.Add(int64(len(body)))
		w.Header().Set("ETag", `"x"`)
		if id := q.Get("uploadId"); id != "" {
			n, _ := strconv.Atoi(q.Get("partNumber"))
			st.uploads[id][n] = body
			return
		}
		st.add(key, version{data: body})
	case "DELETE":
		id := q.Get("versionId")
		if id == "" {
			st.add(key, version{marker: true})
			w.WriteHeader(204)
			return
		}
		if st.keepOld {
			refuse(w, 403, "AccessDenied")
			return
		}
		var left []version
		for _, v := range st.objects[key] {
			if v.id != id {
				left = append(left, v)
			} else if v.marker {
				w.Header().Set("x-amz-delete-marker", "true")
			}
		}
		if st.objects[key] = left; len(left) == 0 {
			delete(st.objects, key)
		}
		w.WriteHeader(204)
	default:
		vs := st.objects[key]
		if len(vs) == 0 || vs[len(vs)-1].marker {
			refuse(w, 404, "NoSuchKey")
			return
		}
		b := vs[len(vs)-1].data
		from, to := 0, len(b)
		if n, _ := strconv.Atoi(q.Get("partNumber")); n > 0 {
			w.Header().Set("x-amz-mp-parts-count", strconv.Itoa((len(b)+partSize-1)/partSize))
			from, to = (n-1)*partSize, min(len(b), n*partSize)
		} else if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err == nil {
			to = min(len(b), to+1)
		}
		w.Header().Set("Content-Length", strconv.Itoa(to-from))
		if to-from < len(b) || q.Has("partNumber") {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to-1, len(b)))
			w.WriteHeader(206)
		}
		if r.Method == "GET" {
			w.Write(b[from:to])
		}
	}
}

func (st *store) bucket(w http.ResponseWriter, r *http.Request, q url.Values) {
	type entry struct {
		Key, VersionId string
		IsLatest       bool
		Size           int
	}
	var keys []string
	for k := range st.objects {
		if strings.HasPrefix(k, q.Get("prefix")) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	switch {
	case q.Has("versions"):
		var out struct {
			XMLName      xml.Name `xml:"ListVersionsResult"`
			Version      []entry
			DeleteMarker []entry
		}
		for _, k := range keys {
			vs := st.objects[k]
			for i := len(vs) - 1; i >= 0; i-- {
				e := entry{k, vs[i].id, i == len(vs)-1, len(vs[i].data)}
				if vs[i].marker {
					out.DeleteMarker = append(out.DeleteMarker, e)
				} else {
					out.Version = append(out.Version, e)
				}
			}
		}
		xml.NewEncoder(w).Encode(out)
	case q.Has("versioning"):
		if st.unversioned {
			io.WriteString(w, "<VersioningConfiguration/>")
			return
		}
		io.WriteString(w, "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>")
	case q.Get("list-type") == "2":
		var out struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			Contents              []entry
			IsTruncated           bool
			NextContinuationToken string `xml:",omitempty"`
		}
		page, _ := strconv.Atoi(q.Get("max-keys"))
		for _, k := range keys {
			if vs := st.objects[k]; !vs[len(vs)-1].marker && k > q.Get("continuation-token") {
				if page > 0 && len(out.Contents) == page {
					out.IsTruncated, out.NextContinuationToken = true, out.Contents[page-1].Key
					break
				}
				out.Contents = append(out.Contents, entry{Key: k, Size: len(vs[len(vs)-1].data)})
			}
		}
		xml.NewEncoder(w).Encode(out)
	case r.Method == "HEAD":
	default:
		refuse(w, 404, "NoSuchLifecycleConfiguration")
	}
}

func quietly(string, ...any) {}

func s3Spec() Spec {
	return Spec{RunID: "test", S3Run: config.S3Run{DurationSeconds: 1, Concurrency: 4, BurstIntervalSeconds: 1, BurstRounds: 1, ObjectMiB: 1,
		ThroughputSeconds: 1, ThroughputClients: 1, ThroughputConcurrency: 4, ThroughputSizesMiB: []int{8}, MaxWriteGiB: 1}}
}

func TestOldVersionsThatCannotBeRemoved(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name                 string
		keepOld, unversioned bool
		allowed              bool
		runs, clean          bool
	}{
		{name: "removable", runs: true, clean: true},
		{name: "not removable", keepOld: true},
		{name: "not removable but allowed", keepOld: true, allowed: true, runs: true},
		{name: "no versions", unversioned: true, runs: true, clean: true},
	} {
		st, s := newStore(t)
		st.keepOld, st.unversioned = c.keepOld, c.unversioned
		st.objects["mz/theirs"] = []version{{id: "0", data: []byte("x")}}
		spec := s3Spec()
		spec.S3Run.LeaveOldVersions = c.allowed
		res := RunS3(ctx, s, spec, quietly)
		if (res.Calls > 0) != c.runs || (res.Error == "") != c.runs || (res.CleanupError == "") != c.clean {
			t.Errorf("%s: %d calls, error %q, cleanup %q, steps %+v", c.name, res.Calls, res.Error, res.CleanupError, res.Steps)
		}
		// The checks of each call use one multipart object, the load far more.
		if !c.runs && st.written.Load() > 40*mib {
			t.Errorf("%s: %d bytes were written", c.name, st.written.Load())
		}
		if c.clean && len(st.objects) != 1 || len(st.objects["mz/theirs"]) != 1 {
			t.Errorf("%s: %d objects left", c.name, len(st.objects))
		}
	}
}

func TestLatencyTestStopsAtTheWriteLimit(t *testing.T) {
	st, s := newStore(t)
	st.unversioned = true
	spec := s3Spec()
	spec.S3Run.DurationSeconds, spec.S3Run.BurstRounds, spec.S3Run.MaxWriteGiB = 60, 1000, 0.1
	if res := RunS3(context.Background(), s, spec, quietly); !res.Capped || res.Calls == 0 || res.Seconds > 30 || res.WrittenBytes > 70*mib {
		t.Errorf("%+v", res)
	}
}

// Reading starts 15 seconds after writing, so these run side by side.
func TestLargeTransfers(t *testing.T) {
	run := func(name string, edit func(*store, *Spec), ok func(ThroughputResult) bool) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, s := newStore(t)
			st.unversioned = true
			spec := s3Spec()
			edit(st, &spec)
			if res := RunThroughput(context.Background(), s, spec, 0, 1, time.Now(), quietly); !ok(res) || res.CleanupError != "" {
				t.Errorf("%+v", res)
			}
		})
	}
	run("healthy", func(*store, *Spec) {}, func(r ThroughputResult) bool {
		return r.Error == "" && r.Complete && r.WriteErrors+r.ReadErrors == 0 && r.WriteCalls > 0 && r.ReadCalls > 0 && r.ReadMiBps > 0
	})
	run("reads that break off", func(st *store, _ *Spec) {
		var n atomic.Int64
		st.before = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != "GET" || !r.URL.Query().Has("partNumber") || n.Add(1)%4 != 0 {
				return false
			}
			w.Header().Set("Content-Length", "1000")
			w.Write([]byte("short"))
			return true
		}
	}, func(r ThroughputResult) bool {
		return r.ReadErrors > 0 && r.ReadErrors < r.ReadCalls && r.WriteErrors == 0 && r.FirstError != ""
	})
	run("write limit", func(_ *store, spec *Spec) {
		spec.S3Run.MaxWriteGiB, spec.S3Run.ThroughputSeconds = 0.05, 2
	}, func(r ThroughputResult) bool { return r.WriteCapped && r.WrittenBytes <= 26*mib })
}
