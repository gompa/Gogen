package llm

import (
	"bytes"
	"io"
	"net/http"
)

// splicedBody re-joins an already-read prefix with the unread remainder of a
// response body, so an oversize body can stream on byte-for-byte; Close
// closes the underlying stream.
type splicedBody struct {
	io.Reader
	io.Closer
}

// readCappedBody buffers a response body up to max bytes for inspection.
//
// When the whole body fits, it is returned and resp.Body is replaced by an
// equivalent reader with ContentLength updated to the buffered size; the
// original stream is closed. When the body is larger than max, the bytes
// already read are spliced back in front of the unread remainder and tooLarge
// is true, leaving the response exactly as it was (ContentLength untouched).
// A read error closes the body and is returned.
func readCappedBody(resp *http.Response, max int) (body []byte, tooLarge bool, err error) {
	head, err := io.ReadAll(io.LimitReader(resp.Body, int64(max)+1))
	if err != nil {
		_ = resp.Body.Close()
		return nil, false, err
	}
	if len(head) > max {
		resp.Body = splicedBody{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
		return nil, true, nil
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(head))
	resp.ContentLength = int64(len(head))
	return head, false, nil
}
