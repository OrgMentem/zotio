// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// livePageWorkers bounds the requests one paged Web read keeps in flight. A
// Web page of 100 objects takes one to two seconds, so a 5000-item library
// read one page at a time takes 100 seconds or more. The client caps the
// whole session at the same number (maxInFlightRequests), so concurrent
// walks share those slots.
var livePageWorkers = 4

// livePage is one response of a paged read.
type livePage struct {
	body    json.RawMessage
	headers http.Header
	// version is the response's Last-Modified-Version, 0 when absent or
	// unusable.
	version int
	// total is the raw Total-Results header.
	total string
	err   error
}

type livePageFetch func(ctx context.Context, params map[string]string) livePage

// livePageFromHeaders builds a livePage from a GetWithResponseHeadersContext
// result.
func livePageFromHeaders(body json.RawMessage, headers http.Header, err error) livePage {
	page := livePage{body: body, headers: headers, err: err}
	if err == nil {
		if version, convErr := strconv.Atoi(strings.TrimSpace(headers.Get("Last-Modified-Version"))); convErr == nil && version > 0 {
			page.version = version
		}
		page.total = headers.Get("Total-Results")
	}
	return page
}

// requestPlan yields a walk's predicted requests one at a time, in the order
// the walk will ask for them. ok stays false once the prediction ends.
type requestPlan func() (params map[string]string, ok bool)

// pageReadahead sends the requests a sequential walk is about to make before
// the walk asks for them, and hands each response back in the walk's own
// order. The walk keeps every check it makes today: it still asks for one
// page at a time and judges each one itself.
//
// The first request is always sent alone. It must report a positive
// Last-Modified-Version, which becomes the walk's baseline. Nothing is read
// ahead until the walk asks for its second page, which it does only after it
// accepted the first. A response read ahead is handed over only when it
// reports the baseline version, so it describes the same library state as a
// sequential read would. Any other outcome ends the readahead for the rest of
// the walk: a response with another version (the library changed during the
// walk), a failed request, or a request the walk did not predict. The
// read-ahead responses are discarded, and the walk sends that request and
// every later one itself, exactly as it did before readahead existed.
//
// A plane that reports no library version keeps its walks sequential. Tag listings keep the ADR 0010 snapshot walk unchanged.
//
// A pageReadahead belongs to one goroutine. close must run when the walk
// ends; it returns only after every read-ahead request has returned.
type pageReadahead struct {
	parent  context.Context
	fetch   livePageFetch
	plan    func(first livePage, params map[string]string) requestPlan
	workers int

	ctx    context.Context // read-ahead requests; canceled by stop and close
	cancel context.CancelFunc
	wg     sync.WaitGroup

	off      bool
	baseline int
	next     requestPlan // set by the first page
	started  bool        // the walk asked past its first page
	pending  []*readaheadPage
}

type readaheadPage struct {
	params map[string]string
	done   chan struct{}
	page   livePage
}

// pageCapEnd is the offset at which a walk that starts at cursor stops after
// pages pages of limit rows: the end to pass to newOffsetReadahead. It is 0
// (no end) when there is no cap, the cursor is not an offset, or the end
// lies beyond the int range.
func pageCapEnd(cursor string, pages, limit int) int {
	start := 0
	if cursor != "" {
		var err error
		if start, err = strconv.Atoi(cursor); err != nil {
			return 0
		}
	}
	if start < 0 || pages <= 0 || limit <= 0 || pages > (math.MaxInt-start)/limit {
		return 0
	}
	return start + pages*limit
}

// newOffsetReadahead reads ahead in a start/limit walk of path. It predicts
// the full pages after the first one up to that page's Total-Results, and up
// to end when end is positive (the walk's own cap; the last page then asks
// only for the rows left before end). No Total-Results means no prediction.
// Each request is built only when a slot opens for it.
func newOffsetReadahead(ctx context.Context, plane, path string, end int, fetch livePageFetch) *pageReadahead {
	r := newPageReadahead(ctx, fetch, func(first livePage, params map[string]string) requestPlan {
		total, present, err := parseTotalResults(first.total)
		start, startErr := strconv.Atoi(params["start"])
		limit, limitErr := strconv.Atoi(params["limit"])
		if err != nil || !present || startErr != nil || limitErr != nil || start < 0 || limit <= 0 {
			return nil
		}
		stop := total
		if end > 0 {
			stop = min(stop, end)
		}
		base := maps.Clone(params)
		offset := start // start of the last predicted page
		return func() (map[string]string, bool) {
			// With 0 <= offset < stop, stop-offset cannot overflow, and the
			// next start offset+limit stays below stop.
			if offset >= stop || limit >= stop-offset {
				offset = stop
				return nil, false
			}
			offset += limit
			request := maps.Clone(base)
			request["start"] = strconv.Itoa(offset)
			if end > 0 && end-offset < limit {
				request["limit"] = strconv.Itoa(end - offset)
			}
			return request, true
		}
	})
	r.off = r.off || isLocalZoteroAPI(plane) || isTagListing(path)
	return r
}

// newListReadahead reads ahead a known sequence of n requests, such as one
// keyed read per chunk of keys; request(i) builds the i-th. The walk's first
// request must be request(0).
func newListReadahead(ctx context.Context, plane string, n int, request func(i int) map[string]string, fetch livePageFetch) *pageReadahead {
	r := newPageReadahead(ctx, fetch, func(_ livePage, params map[string]string) requestPlan {
		if n < 2 || !maps.Equal(request(0), params) {
			return nil
		}
		i := 0
		return func() (map[string]string, bool) {
			if i >= n-1 {
				return nil, false
			}
			i++
			return request(i), true
		}
	})
	r.off = r.off || isLocalZoteroAPI(plane)
	return r
}

func newPageReadahead(ctx context.Context, fetch livePageFetch, plan func(livePage, map[string]string) requestPlan) *pageReadahead {
	if ctx == nil {
		ctx = context.Background()
	}
	prefetchCtx, cancel := context.WithCancel(ctx)
	return &pageReadahead{
		parent:  ctx,
		fetch:   fetch,
		plan:    plan,
		workers: livePageWorkers,
		ctx:     prefetchCtx,
		cancel:  cancel,
		off:     livePageWorkers < 2,
	}
}

// get returns the response to params, read ahead when the walk predicted it.
func (r *pageReadahead) get(params map[string]string) livePage {
	if err := r.parent.Err(); err != nil {
		r.stop()
		return livePage{err: err}
	}
	if r.off {
		return r.fetch(r.parent, params)
	}
	if r.next != nil && !r.started {
		// The walk asks for its second page only after it accepted the
		// first, so reading ahead starts here and never earlier.
		r.started = true
		predicted, ok := r.next()
		if !ok || !maps.Equal(predicted, params) {
			r.stop()
			return r.fetch(r.parent, params)
		}
		r.launch(predicted)
		r.fill()
	}
	if len(r.pending) > 0 {
		head := r.pending[0]
		if !maps.Equal(head.params, params) {
			r.stop()
			return r.fetch(r.parent, params)
		}
		r.pending = r.pending[1:]
		select {
		case <-head.done:
		case <-r.parent.Done():
		}
		// Both cases can be ready. Never consume a buffered page, retry its
		// request, or replenish the queue once the caller has stopped.
		if err := r.parent.Err(); err != nil {
			r.stop()
			return livePage{err: err}
		}
		if head.page.err != nil || head.page.version != r.baseline {
			r.stop()
			return r.fetch(r.parent, params)
		}
		r.fill()
		return head.page
	}
	page := r.fetch(r.parent, params)
	if r.next != nil || page.err != nil {
		// A request past the prediction, or a first page that failed and
		// may be retried as the first page.
		return page
	}
	if page.version <= 0 {
		// Nothing proves later pages describe the same library state.
		r.off = true
		return page
	}
	if r.next = r.plan(page, params); r.next == nil {
		r.off = true
		return page
	}
	r.baseline = page.version
	return page
}

// fill keeps up to workers requests in flight, in the predicted order.
func (r *pageReadahead) fill() {
	for len(r.pending) < r.workers {
		params, ok := r.next()
		if !ok {
			return
		}
		r.launch(params)
	}
}

func (r *pageReadahead) launch(params map[string]string) {
	p := &readaheadPage{params: params, done: make(chan struct{})}
	r.pending = append(r.pending, p)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(p.done)
		p.page = r.fetch(r.ctx, p.params)
	}()
}

// stop discards every read-ahead request and makes the rest of the walk
// sequential.
func (r *pageReadahead) stop() {
	r.off = true
	r.cancel()
	r.pending = nil
}

// close cancels read-ahead requests still in flight and waits for them.
func (r *pageReadahead) close() {
	r.cancel()
	r.wg.Wait()
}
