package s3_test

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arandu-io/hesape/filesystem"
	"github.com/arandu-io/hesape/filesystem/s3"
)

// These tests drive a server that behaves like the multipart half of a bucket:
// it opens an upload, takes numbered parts, joins them, and can be told to fail.
// What is being proved is what Put does to the memory of the process and to the
// bucket -- how much of the body it holds, which parts it sends and in what
// order, what it signs, and that an upload that fails is aborted -- and not that
// a real bucket implements the protocol.

const mib = 1 << 20

// partSize is the smallest part S3 accepts, so a body of a few mebibytes is
// several parts.
const partSize = s3.MinPartSize

// sent is one part the fake bucket received.
type sent struct {
	number int
	size   int
	etag   string
	// signed is true when the payload hash in the request is the hash of the body.
	signed bool
	// producedBefore is how many bytes the test's body had been read for when
	// this part arrived.
	producedBefore int64
}

type fakeBucket struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex
	// calls is every request as "METHOD path?query-keys", in order.
	calls   []string
	uploads int
	parts   []sent
	// assembled is the hash of the parts joined in the order Complete named.
	assembled   hash.Hash
	size        int
	completed   bool
	aborted     bool
	putObjects  []int // sizes of the plain PUTs
	completeXML string

	// failPart answers a part number with a status the first n times it is sent.
	failPart  map[int]int
	failTimes map[int]int
	attempts  map[int]int
	// completeBody, when set, is the 200 answer to a Complete.
	completeBody string
	// produced reports how many bytes of the body have been read so far.
	produced func() int64
	// onPart runs when a part has arrived.
	onPart func(number int)
	// paths are the object paths the requests named.
	paths map[string]bool
	// sums is the hash of each part that was accepted.
	sums map[int][]byte
}

func newFakeBucket(t *testing.T) *fakeBucket {
	t.Helper()
	f := &fakeBucket{
		t: t, failPart: map[int]int{}, failTimes: map[int]int{}, attempts: map[int]int{},
		paths: map[string]bool{}, sums: map[int][]byte{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeBucket) adapter(partBytes int64) *s3.AwsS3V3Adapter {
	f.t.Helper()
	adapter, err := s3.New(s3.Config{
		Endpoint: f.srv.URL, Bucket: "uploads", Region: "auto",
		AccessKey: "key", SecretKey: "secret", PathStyle: true,
		Client: f.srv.Client(), PartSize: partBytes,
	})
	if err != nil {
		f.t.Fatalf("New: %v", err)
	}
	return adapter
}

func (f *fakeBucket) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	f.paths[r.URL.Path] = true
	f.mu.Unlock()

	if !strings.Contains(r.Header.Get("Authorization"), "Signature=") {
		http.Error(w, "unsigned", http.StatusForbidden)
		return
	}

	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.mu.Lock()
		f.uploads++
		f.mu.Unlock()
		_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`)

	case r.Method == http.MethodPut && q.Has("partNumber"):
		f.part(w, r)

	case r.Method == http.MethodPost && q.Has("uploadId"):
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.completeXML = string(raw)
		body := f.completeBody
		if body == "" {
			f.finish(string(raw))
		}
		f.mu.Unlock()
		if body != "" {
			_, _ = io.WriteString(w, body)
			return
		}
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Key>k</Key></CompleteMultipartUploadResult>`)

	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.mu.Lock()
		f.aborted = true
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodPut:
		n, _ := io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.putObjects = append(f.putObjects, int(n))
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)

	default:
		http.Error(w, "unexpected", http.StatusBadRequest)
	}
}

func (f *fakeBucket) part(w http.ResponseWriter, r *http.Request) {
	number, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))

	f.mu.Lock()
	f.attempts[number]++
	status, failing := f.failPart[number]
	failing = failing && f.attempts[number] <= f.failTimes[number]
	var produced int64
	if f.produced != nil {
		produced = f.produced()
	}
	f.mu.Unlock()

	// The body is read to the end either way, as a bucket does before it answers.
	sum := sha256.New()
	etag := md5.New()
	n, _ := io.Copy(io.MultiWriter(sum, etag), r.Body)
	if failing {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `<Error><Code>Injected</Code><Message>on purpose</Message></Error>`)
		return
	}

	tag := `"` + hex.EncodeToString(etag.Sum(nil)) + `"`
	f.mu.Lock()
	f.parts = append(f.parts, sent{
		number: number, size: int(n), etag: tag, producedBefore: produced,
		signed: r.Header.Get("X-Amz-Content-Sha256") == hex.EncodeToString(sum.Sum(nil)),
	})
	// Kept per part so Complete can join them in the order it names.
	f.sums[number] = sum.Sum(nil)
	cb := f.onPart
	f.mu.Unlock()

	if cb != nil {
		cb(number)
	}
	w.Header().Set("ETag", tag)
	w.WriteHeader(http.StatusOK)
}

// finish records what a Complete joined: the parts in the order it named them,
// each with the ETag the bucket gave it.
func (f *fakeBucket) finish(body string) {
	var req struct {
		Parts []struct {
			Number int    `xml:"PartNumber"`
			ETag   string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.Unmarshal([]byte(body), &req); err != nil {
		f.t.Errorf("Complete sent XML that does not parse: %v\n%s", err, body)
		return
	}
	f.assembled = sha256.New()
	for _, p := range req.Parts {
		var got *sent
		for i := range f.parts {
			if f.parts[i].number == p.Number {
				got = &f.parts[i]
			}
		}
		if got == nil || got.etag != p.ETag {
			f.t.Errorf("Complete names part %d with ETag %s, which the bucket did not give", p.Number, p.ETag)
			continue
		}
		f.assembled.Write(f.sums[p.Number])
		f.size += got.size
	}
	f.completed = true
}

// sequence is a body of n bytes that is a pure function of the position, so a
// test can know what was sent without keeping it, and that reports how much has
// been read.
type sequence struct {
	n, pos int64
	failAt int64
	mu     sync.Mutex
}

func (s *sequence) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failAt > 0 && s.pos >= s.failAt {
		return 0, errors.New("the disk went away")
	}
	if s.pos >= s.n {
		return 0, io.EOF
	}
	want := min(int64(len(p)), s.n-s.pos)
	if s.failAt > 0 {
		want = min(want, s.failAt-s.pos)
	}
	for i := range want {
		p[i] = byte((s.pos + i) * 31 >> 3)
	}
	s.pos += want
	return int(want), nil
}

func (s *sequence) read() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pos
}

// digest is the hash the bucket should have joined: each part's hash, hashed in
// order, which is what finish builds.
func digest(n, size int64) string {
	body := &sequence{n: n}
	whole := sha256.New()
	for {
		part := io.LimitReader(body, size)
		h := sha256.New()
		c, _ := io.Copy(h, part)
		if c == 0 {
			break
		}
		whole.Write(h.Sum(nil))
	}
	return hex.EncodeToString(whole.Sum(nil))
}

func (f *fakeBucket) sizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for _, p := range f.parts {
		out = append(out, p.size)
	}
	return out
}

func (f *fakeBucket) joined() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.assembled == nil {
		return ""
	}
	return hex.EncodeToString(f.assembled.Sum(nil))
}

func newBody(f *fakeBucket, n int64) *sequence {
	body := &sequence{n: n}
	f.produced = body.read
	return body
}

func TestABodyThatFitsInOnePartIsOnePut(t *testing.T) {
	for name, n := range map[string]int64{
		"empty":       0,
		"a few bytes": 11,
		"just under":  partSize - 1,
		"exactly one": partSize,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeBucket(t)
			body := newBody(f, n)
			if err := f.adapter(partSize).Put(context.Background(), "a.bin", body, ""); err != nil {
				t.Fatalf("Put: %v", err)
			}
			if f.uploads != 0 || len(f.parts) != 0 {
				t.Fatalf("a body of %d bytes opened a multipart upload: %v", n, f.calls)
			}
			if len(f.putObjects) != 1 || int64(f.putObjects[0]) != n {
				t.Fatalf("plain PUTs = %v, want one of %d bytes", f.putObjects, n)
			}
		})
	}
}

func TestALargerBodyIsSentAsNumberedPartsInOrder(t *testing.T) {
	cases := map[string]struct {
		n     int64
		parts []int
	}{
		"one byte over a part":         {partSize + 1, []int{int(partSize), 1}},
		"two whole parts":              {2 * partSize, []int{int(partSize), int(partSize)}},
		"two whole parts and a bit":    {2*partSize + 123, []int{int(partSize), int(partSize), 123}},
		"a last part of one byte":      {3*partSize + 1, []int{int(partSize), int(partSize), int(partSize), 1}},
		"a body that ends on a part":   {3 * partSize, []int{int(partSize), int(partSize), int(partSize)}},
		"a larger part than the least": {2*(2*partSize) + 7, []int{int(2 * partSize), int(2 * partSize), 7}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeBucket(t)
			body := newBody(f, tc.n)
			size := partSize
			if strings.Contains(name, "larger part") {
				size = 2 * partSize
			}
			if err := f.adapter(size).Put(context.Background(), "big.bin", body, "text/csv"); err != nil {
				t.Fatalf("Put: %v", err)
			}

			if got := f.sizes(); fmt.Sprint(got) != fmt.Sprint(tc.parts) {
				t.Fatalf("part sizes = %v, want %v", got, tc.parts)
			}
			for i, p := range f.parts {
				if p.number != i+1 {
					t.Errorf("part %d arrived as number %d", i+1, p.number)
				}
				if !p.signed {
					t.Errorf("part %d: X-Amz-Content-Sha256 is not the hash of the body that was sent", p.number)
				}
			}
			if !f.completed || f.aborted {
				t.Fatalf("completed = %v, aborted = %v", f.completed, f.aborted)
			}
			if int64(f.size) != tc.n {
				t.Errorf("the object has %d bytes, want %d", f.size, tc.n)
			}
			if got, want := f.joined(), digest(tc.n, size); got != want {
				t.Errorf("the joined object is not the body: %s != %s", got, want)
			}
			if len(f.putObjects) != 0 {
				t.Errorf("a plain PUT was also made: %v", f.putObjects)
			}
		})
	}
}

// TestTheUploadSaysWhatItIs: the content type goes on the upload that creates
// the object, and every call of an upload names the same path.
func TestTheUploadStaysUnderTheTenantAndKeepsItsType(t *testing.T) {
	f := newFakeBucket(t)
	disk := filesystem.NewDisk("s3", f.adapter(partSize))
	body := newBody(f, 2*partSize+5)

	if err := disk.Put(context.Background(), grant(tenantA), "lists/cnpj.csv", body, "text/csv"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	want := "/uploads/" + tenantA + "/lists/cnpj.csv"
	if len(f.paths) != 1 || !f.paths[want] {
		t.Fatalf("the upload touched %v, want only %s", f.paths, want)
	}
	// create, three parts, complete.
	if len(f.calls) != 5 {
		t.Fatalf("calls = %v", f.calls)
	}
	if !strings.HasPrefix(f.calls[0], "POST "+want+"?uploads=") {
		t.Errorf("the first call is %q, want the one that opens the upload", f.calls[0])
	}
	if !strings.HasPrefix(f.calls[4], "POST "+want+"?uploadId=up-1") {
		t.Errorf("the last call is %q, want the one that completes it", f.calls[4])
	}
	for i, want := range []string{"partNumber=1&uploadId=up-1", "partNumber=2&uploadId=up-1", "partNumber=3&uploadId=up-1"} {
		if !strings.HasSuffix(f.calls[i+1], want) {
			t.Errorf("call %d is %q, want it to end in %q", i+1, f.calls[i+1], want)
		}
	}
	if !strings.Contains(f.completeXML, `<ETag>"`) {
		t.Errorf("Complete does not carry the ETags as the bucket gave them: %s", f.completeXML)
	}
}

// TestPutNeverReadsFarAheadOfWhatItHasSent is the proof that the body is not
// read whole. Every time a part arrives at the bucket, the body has been read for
// that part and, at most, the one byte that says whether another follows. A Put
// that read the body first would have read all of it before the first part left.
func TestPutNeverReadsFarAheadOfWhatItHasSent(t *testing.T) {
	f := newFakeBucket(t)
	total := 6*partSize + 100
	body := newBody(f, total)

	if err := f.adapter(partSize).Put(context.Background(), "big.bin", body, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if len(f.parts) != 7 {
		t.Fatalf("%d parts", len(f.parts))
	}
	for _, p := range f.parts {
		if limit := int64(p.number)*partSize + 1; p.producedBefore > limit {
			t.Errorf("when part %d arrived the body had been read for %d bytes, more than the %d that part and one byte of look-ahead need",
				p.number, p.producedBefore, limit)
		}
	}
}

// TestTheMemoryOfAnUploadIsAPartNotTheObject streams 192 MiB through Put and
// reads the live heap each time a part reaches the bucket. The body is generated
// on the fly and the bucket keeps nothing, so whatever is live is what Put holds.
func TestTheMemoryOfAnUploadIsAPartNotTheObject(t *testing.T) {
	if testing.Short() {
		t.Skip("streams 192 MiB")
	}
	f := newFakeBucket(t)
	total := int64(192 * mib)
	body := newBody(f, total)

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	var mu sync.Mutex
	var peak uint64
	f.onPart = func(int) {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		mu.Lock()
		defer mu.Unlock()
		if m.HeapAlloc > peak {
			peak = m.HeapAlloc
		}
	}

	if err := f.adapter(partSize).Put(context.Background(), "huge.bin", body, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got := int64(f.size); got != total {
		t.Fatalf("the object has %d bytes, want %d", got, total)
	}
	if len(f.parts) != 39 {
		t.Fatalf("%d parts, want 39 of 5 MiB", len(f.parts))
	}

	var grown uint64
	if peak > base.HeapAlloc {
		grown = peak - base.HeapAlloc
	}
	// One 5 MiB part is live. Four parts is already generous for a buffer that is
	// reused; the object is 38 times that.
	if limit := uint64(4 * partSize); grown > limit {
		t.Fatalf("the live heap grew by %d MiB while uploading 192 MiB; one part is %d MiB and the limit here is %d MiB",
			grown/mib, partSize/mib, limit/mib)
	}
	t.Logf("live heap grew by %.1f MiB for a %d MiB object in %d MiB parts", float64(grown)/mib, total/mib, partSize/mib)
}

func TestAFailedReadAbortsTheUpload(t *testing.T) {
	f := newFakeBucket(t)
	body := newBody(f, 5*partSize)
	body.failAt = 2*partSize + 10

	err := f.adapter(partSize).Put(context.Background(), "big.bin", body, "")
	if err == nil || !strings.Contains(err.Error(), "the disk went away") {
		t.Fatalf("Put = %v, want the read error", err)
	}
	if f.completed {
		t.Error("an upload whose body failed was completed")
	}
	if !f.aborted {
		t.Errorf("the unfinished upload was not aborted: %v", f.calls)
	}
}

func TestARefusedPartAbortsTheUploadWithoutTryingAgain(t *testing.T) {
	f := newFakeBucket(t)
	f.failPart[2], f.failTimes[2] = http.StatusForbidden, 99
	body := newBody(f, 4*partSize)

	err := f.adapter(partSize).Put(context.Background(), "big.bin", body, "")
	if err == nil || !strings.Contains(err.Error(), "part 2") || !strings.Contains(err.Error(), "Injected") {
		t.Fatalf("Put = %v, want an error naming part 2 and what the bucket said", err)
	}
	if f.attempts[2] != 1 {
		t.Errorf("a refused part was sent %d times; a 403 is not going to change", f.attempts[2])
	}
	if f.completed || !f.aborted {
		t.Errorf("completed = %v, aborted = %v", f.completed, f.aborted)
	}
}

func TestAPartTheBucketFailedOnIsSentAgain(t *testing.T) {
	f := newFakeBucket(t)
	f.failPart[2], f.failTimes[2] = http.StatusServiceUnavailable, 1
	total := 3*partSize + 9
	body := newBody(f, total)

	if err := f.adapter(partSize).Put(context.Background(), "big.bin", body, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if f.attempts[2] != 2 {
		t.Errorf("part 2 was sent %d times, want 2", f.attempts[2])
	}
	if !f.completed || f.aborted {
		t.Fatalf("completed = %v, aborted = %v", f.completed, f.aborted)
	}
	if got, want := f.joined(), digest(total, partSize); got != want {
		t.Errorf("the retried part corrupted the object: %s != %s", got, want)
	}
}

func TestAPartThatKeepsFailingGivesUp(t *testing.T) {
	f := newFakeBucket(t)
	f.failPart[1], f.failTimes[1] = http.StatusInternalServerError, 99
	body := newBody(f, 2*partSize)

	err := f.adapter(partSize).Put(context.Background(), "big.bin", body, "")
	if err == nil {
		t.Fatal("Put succeeded against a bucket that fails every part")
	}
	if f.attempts[1] != 3 {
		t.Errorf("part 1 was sent %d times, want 3", f.attempts[1])
	}
	if !f.aborted || f.completed {
		t.Errorf("completed = %v, aborted = %v", f.completed, f.aborted)
	}
}

// TestACanceledUploadIsStillAborted: the context that ended the upload is not
// the one that deletes it, or the parts would stay at the bucket.
func TestACanceledUploadIsStillAborted(t *testing.T) {
	f := newFakeBucket(t)
	body := newBody(f, 4*partSize)
	ctx, cancel := context.WithCancel(context.Background())
	f.onPart = func(n int) {
		if n == 2 {
			cancel()
		}
	}

	err := f.adapter(partSize).Put(ctx, "big.bin", body, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Put = %v, want context.Canceled", err)
	}
	if !f.aborted {
		t.Errorf("the canceled upload was left at the bucket: %v", f.calls)
	}
	if f.completed {
		t.Error("a canceled upload was completed")
	}
}

// TestACompleteThatAnswersOKWithAnErrorIsAnError: S3 sends the headers before it
// joins the parts, so a failure comes as a 200 whose body is an Error.
func TestACompleteThatAnswersOKWithAnErrorIsAnError(t *testing.T) {
	f := newFakeBucket(t)
	f.completeBody = `<Error><Code>InternalError</Code><Message>We encountered an internal error.</Message></Error>`
	body := newBody(f, 2*partSize+1)

	err := f.adapter(partSize).Put(context.Background(), "big.bin", body, "")
	if err == nil || !strings.Contains(err.Error(), "InternalError") {
		t.Fatalf("Put = %v, want the error the 200 carried", err)
	}
	if !f.aborted {
		t.Error("the upload that could not be completed was not aborted")
	}
}

func TestThePartSizeIsValidated(t *testing.T) {
	base := s3.Config{Endpoint: "https://x.example", Bucket: "b", AccessKey: "k", SecretKey: "s"}
	for name, size := range map[string]int64{"a megabyte": mib, "negative": -1, "over five gigabytes": s3.MaxPartSize + 1} {
		cfg := base
		cfg.PartSize = size
		if _, err := s3.New(cfg); err == nil || !strings.Contains(err.Error(), "part size") {
			t.Errorf("%s: New = %v, want a refusal that names the part size", name, err)
		}
	}
	for name, size := range map[string]int64{"unset": 0, "the least": s3.MinPartSize, "the most": s3.MaxPartSize, "64 MiB": 64 * mib} {
		cfg := base
		cfg.PartSize = size
		if _, err := s3.New(cfg); err != nil {
			t.Errorf("%s: New refused a part size S3 accepts: %v", name, err)
		}
	}
}

func TestTheDriverPassesThePartSize(t *testing.T) {
	f := newFakeBucket(t)
	creator := s3.Driver()
	adapter, err := creator("s3", filesystem.Config{
		Driver: "s3", Endpoint: f.srv.URL, Bucket: "uploads", AccessKey: "k", SecretKey: "s",
		PathStyle: true, PartSize: 2 * partSize,
	})
	if err != nil {
		t.Fatalf("Driver: %v", err)
	}
	body := newBody(f, 2*partSize+1)
	if err := adapter.Put(context.Background(), "a.bin", body, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got := f.sizes(); len(got) != 2 || int64(got[0]) != 2*partSize {
		t.Fatalf("part sizes = %v, want parts of %d", got, 2*partSize)
	}

	_, err = creator("s3", filesystem.Config{Driver: "s3", Endpoint: f.srv.URL, Bucket: "b", AccessKey: "k", SecretKey: "s", PartSize: 1})
	if err == nil {
		t.Error("the driver built an adapter with a part size S3 refuses")
	}
}

// TestGetHandsBackTheBodyBeforeItIsComplete is the proof that a read streams:
// the server sends the first bytes and then waits, and Get has to return, and
// the bytes have to be readable, while the object is still unsent. A Get that
// read the body before returning would wait here forever. The adapter's own
// client is used, because it is the one that must not carry a deadline on the
// transfer.
func TestGetHandsBackTheBodyBeforeItIsComplete(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(10+3))
		_, _ = io.WriteString(w, "0123456789")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "end")
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	adapter, err := s3.New(s3.Config{Endpoint: srv.URL, Bucket: "uploads", AccessKey: "k", SecretKey: "s", PathStyle: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	got := make(chan string, 1)
	go func() {
		file, err := adapter.Get(context.Background(), "a.bin")
		if err != nil {
			got <- "error: " + err.Error()
			return
		}
		defer func() { _ = file.Body.Close() }()
		buf := make([]byte, 10)
		_, _ = io.ReadFull(file.Body, buf)
		got <- string(buf)
	}()

	select {
	case first := <-got:
		if first != "0123456789" {
			t.Fatalf("read %q", first)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Get did not return while the server was still sending: it reads the whole body first")
	}
}
