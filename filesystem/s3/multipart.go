package s3

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxParts is how many parts one multipart upload takes, which is a limit of the
// protocol and not of this package.
const maxParts = 10000

// partAttempts is how many times one part is sent before the upload is given
// up. A part is in memory, so sending it again costs nothing but the transfer,
// and a failure at the 2 GB mark of a 2.3 GB upload is the one that should not
// start over from the first byte.
const partAttempts = 3

// retryDelay is the wait before a part is sent again, multiplied by the attempt.
const retryDelay = 250 * time.Millisecond

// abortTimeout bounds the call that deletes an unfinished upload. It runs after
// the context that started the upload may already be over, so it has a deadline
// of its own.
const abortTimeout = 30 * time.Second

// readPart reads up to size bytes from r into buf, growing it as the bytes
// arrive, and returns what it read. It is shorter than size only when r ended.
//
// The buffer starts small and doubles up to size, so a body of a few kilobytes
// is not given a sixteen-megabyte allocation to be read into.
func readPart(r io.Reader, buf []byte, size int64) ([]byte, error) {
	if buf == nil {
		buf = make([]byte, 0, min(size, 64<<10))
	}
	for {
		if int64(len(buf)) == size {
			return buf, nil
		}
		if len(buf) == cap(buf) {
			grown := make([]byte, len(buf), min(int64(cap(buf))*2, size))
			copy(grown, buf)
			buf = grown
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		switch {
		case errors.Is(err, io.EOF):
			return buf, nil
		case err != nil:
			return nil, err
		}
	}
}

// putMultipart sends first as part one and then reads the rest of body one part
// at a time into the same buffer, so that what is held in memory never exceeds
// one part. ahead is the byte already read past first.
func (a *AwsS3V3Adapter) putMultipart(ctx context.Context, storedPath string, first []byte, ahead byte, body io.Reader, contentType string) (err error) {
	uploadID, err := a.createMultipart(ctx, storedPath, contentType)
	if err != nil {
		return err
	}
	// Whatever ends the upload short of its last part -- a failed part, a body
	// that errored, a canceled context -- the unfinished upload is deleted, with
	// a context that outlives the one that was canceled. Left alone it stays at
	// the bucket, invisible to a listing and billed by the byte.
	done := false
	defer func() {
		if done {
			return
		}
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
		defer cancel()
		if abortErr := a.abortMultipart(abortCtx, storedPath, uploadID); abortErr != nil {
			err = fmt.Errorf("%w (and the unfinished upload could not be aborted: %v)", err, abortErr)
		}
	}()

	var parts []uploadedPart
	buf := first[:len(first):len(first)]
	for number, last := 1, false; ; number++ {
		if number > maxParts {
			return fmt.Errorf("filesystem/s3: uploading %s: more than %d parts of %d bytes; raise PartSize",
				storedPath, maxParts, a.partSize)
		}
		etag, err := a.uploadPart(ctx, storedPath, uploadID, number, buf)
		if err != nil {
			return err
		}
		parts = append(parts, uploadedPart{Number: number, ETag: etag})
		if last {
			break
		}

		// The next part starts with the byte that was read ahead. buf is the
		// same array the part just sent was in: it has been sent, so it is
		// reused rather than a second one allocated.
		buf = buf[:cap(buf)]
		buf[0] = ahead
		rest, err := readPart(body, buf[:1], a.partSize)
		if err != nil {
			return fmt.Errorf("filesystem/s3: reading the body of %s: %w", storedPath, err)
		}
		buf = rest
		if int64(len(buf)) < a.partSize {
			last = true
			continue
		}
		var probe [1]byte
		switch _, err := io.ReadFull(body, probe[:]); {
		case errors.Is(err, io.EOF):
			last = true
		case err != nil:
			return fmt.Errorf("filesystem/s3: reading the body of %s: %w", storedPath, err)
		default:
			ahead = probe[0]
		}
	}

	if err := a.completeMultipart(ctx, storedPath, uploadID, parts); err != nil {
		return err
	}
	done = true
	return nil
}

// uploadedPart is a part the bucket accepted: its number and the ETag it gave.
type uploadedPart struct {
	Number int
	ETag   string
}

// multipartRequest builds a signed request on the object with a query.
func (a *AwsS3V3Adapter) multipartRequest(ctx context.Context, method, storedPath string, query url.Values, body []byte) (*http.Request, error) {
	req, err := a.request(ctx, method, storedPath, body)
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = canonicalQuery(query)
	return req, nil
}

// createMultipart starts an upload and returns the id every later call names.
func (a *AwsS3V3Adapter) createMultipart(ctx context.Context, storedPath, contentType string) (string, error) {
	ctx, cancel := a.controlContext(ctx)
	defer cancel()

	req, err := a.multipartRequest(ctx, http.MethodPost, storedPath, url.Values{"uploads": {""}}, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", contentType)
	a.sign(req, nil)

	resp, err := a.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("filesystem/s3: starting the upload of %s: %w", storedPath, err)
	}
	defer drain(resp)
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("filesystem/s3: starting the upload of %s: %s", storedPath, describe(resp))
	}

	var result struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil || result.UploadID == "" {
		return "", fmt.Errorf("filesystem/s3: starting the upload of %s: the bucket sent no upload id", storedPath)
	}
	return result.UploadID, nil
}

// uploadPart sends one part and returns its ETag, trying again when the failure
// is the network's or the bucket's and not the request's.
func (a *AwsS3V3Adapter) uploadPart(ctx context.Context, storedPath, uploadID string, number int, payload []byte) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= partAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("filesystem/s3: uploading part %d of %s: %w", number, storedPath, ctx.Err())
			case <-time.After(time.Duration(attempt-1) * retryDelay):
			}
		}
		etag, retry, err := a.sendPart(ctx, storedPath, uploadID, number, payload)
		if err == nil {
			return etag, nil
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return "", lastErr
}

// sendPart is one attempt. retry reports whether another is worth making.
func (a *AwsS3V3Adapter) sendPart(ctx context.Context, storedPath, uploadID string, number int, payload []byte) (etag string, retry bool, err error) {
	ctx, cancel := a.uploadContext(ctx)
	defer cancel()

	query := url.Values{"partNumber": {strconv.Itoa(number)}, "uploadId": {uploadID}}
	req, err := a.multipartRequest(ctx, http.MethodPut, storedPath, query, payload)
	if err != nil {
		return "", false, err
	}
	a.sign(req, payload)

	resp, err := a.client.Do(req)
	if err != nil {
		// A canceled or expired context is the caller's decision, not the
		// network's, and trying again would only undo it.
		return "", ctx.Err() == nil, fmt.Errorf("filesystem/s3: uploading part %d of %s: %w", number, storedPath, err)
	}
	defer drain(resp)

	if resp.StatusCode >= 300 {
		return "", resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests,
			fmt.Errorf("filesystem/s3: uploading part %d of %s: %s", number, storedPath, describe(resp))
	}
	etag = resp.Header.Get("ETag")
	if etag == "" {
		return "", false, fmt.Errorf("filesystem/s3: uploading part %d of %s: the bucket sent no ETag, which completing the upload needs", number, storedPath)
	}
	return etag, false, nil
}

// completeMultipart joins the parts into the object.
func (a *AwsS3V3Adapter) completeMultipart(ctx context.Context, storedPath, uploadID string, parts []uploadedPart) error {
	ctx, cancel := a.controlContext(ctx)
	defer cancel()

	var b strings.Builder
	b.WriteString("<CompleteMultipartUpload>")
	for _, p := range parts {
		// The ETag is written as the bucket sent it, quotes and all. xml.Marshal
		// would turn the quotes into character references, which is the same
		// value to a parser and a different one to the services that compare the
		// text.
		fmt.Fprintf(&b, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", p.Number, escapeXML(p.ETag))
	}
	b.WriteString("</CompleteMultipartUpload>")
	payload := []byte(b.String())

	req, err := a.multipartRequest(ctx, http.MethodPost, storedPath, url.Values{"uploadId": {uploadID}}, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/xml")
	a.sign(req, payload)

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("filesystem/s3: completing the upload of %s: %w", storedPath, err)
	}
	defer drain(resp)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("filesystem/s3: completing the upload of %s: %s", storedPath, describe(resp))
	}

	// S3 can answer 200 and put the failure in the body, because the headers go
	// out before the parts are joined. A 200 that is an error would otherwise be
	// reported as a stored object.
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var failure struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if err := xml.Unmarshal(raw, &failure); err == nil && failure.XMLName.Local == "Error" {
		return fmt.Errorf("filesystem/s3: completing the upload of %s: %s: %s", storedPath, failure.Code, failure.Message)
	}
	return nil
}

// abortMultipart deletes an unfinished upload and the parts sent so far.
func (a *AwsS3V3Adapter) abortMultipart(ctx context.Context, storedPath, uploadID string) error {
	req, err := a.multipartRequest(ctx, http.MethodDelete, storedPath, url.Values{"uploadId": {uploadID}}, nil)
	if err != nil {
		return err
	}
	a.sign(req, nil)

	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return errors.New(describe(resp))
	}
	return nil
}

// uploadContext bounds one upload request when the adapter owns its client.
func (a *AwsS3V3Adapter) uploadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if !a.bounded {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, uploadTimeout)
}

// controlContext bounds a call that moves no object data.
func (a *AwsS3V3Adapter) controlContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if !a.bounded {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, answerTimeout)
}

// escapeXML escapes what XML text cannot carry, and leaves quotation marks.
func escapeXML(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
