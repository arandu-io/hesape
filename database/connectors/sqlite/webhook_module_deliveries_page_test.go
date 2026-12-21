package sqlite_test

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/arandu-io/hesape/validation"
	"github.com/arandu-io/hesape/webhook"
)

// pagedDelivery is a delivery a paging test records: when, and in which state
// it is left.
type pagedDelivery struct {
	id     string
	at     time.Duration
	status string
}

// pagingWorld records the deliveries on one endpoint of the tenant, each at
// its own moment of the clock, and leaves each in its state.
func pagingWorld(t *testing.T, deliveries []pagedDelivery) *world {
	t.Helper()
	clk := newClock(epoch)
	tg := newTarget(t, true)
	w := strictWorld(t, tg, clk, nil)
	importStandard(t, w, "ep_pages", tg.baseURL+"/hooks", stdSecret)
	ctx := context.Background()
	for _, d := range deliveries {
		clk.Set(epoch.Add(d.at))
		if _, err := w.module.Send(ctx, dispatch(tenant), "ep_pages", webhook.Message{ID: d.id, Event: "invoice.paid", Body: []byte(`{}`)}); err != nil {
			t.Fatalf("sending %s: %v", d.id, err)
		}
		if d.status != "" && d.status != webhook.DeliveryPending {
			if _, err := webhook.Deliveries(w.db).WhereKey(d.id).Update(ctx, dispatch(tenant), map[string]any{"status": d.status}); err != nil {
				t.Fatalf("leaving %s %s: %v", d.id, d.status, err)
			}
		}
	}
	return w
}

// readAll pages q to its end and answers the ids in the order the pages gave
// them, and how many pages it took.
func readAll(t *testing.T, w *world, q webhook.DeliveryPageQuery) ([]string, int) {
	t.Helper()
	var ids []string
	pages := 0
	for {
		page, err := w.module.EndpointService().DeliveriesPage(context.Background(), manager(tenant), "ep_pages", q)
		if err != nil {
			t.Fatalf("reading page %d: %v", pages+1, err)
		}
		pages++
		if len(page.Deliveries) > q.Limit && q.Limit > 0 {
			t.Fatalf("page %d holds %d deliveries, more than the limit of %d", pages, len(page.Deliveries), q.Limit)
		}
		for _, d := range page.Deliveries {
			ids = append(ids, d.ID)
		}
		if page.Next == "" {
			return ids, pages
		}
		if pages > 100 {
			t.Fatal("the pages never ended")
		}
		q.After = page.Next
	}
}

// newestFirst is the order the listing promises: created_at descending, then
// id descending.
func newestFirst(deliveries []pagedDelivery, keep func(pagedDelivery) bool) []string {
	kept := []pagedDelivery{}
	for _, d := range deliveries {
		if keep == nil || keep(d) {
			kept = append(kept, d)
		}
	}
	slices.SortFunc(kept, func(a, b pagedDelivery) int {
		if c := cmp.Compare(b.at, a.at); c != 0 {
			return c
		}
		return cmp.Compare(b.id, a.id)
	})
	ids := make([]string, len(kept))
	for i, d := range kept {
		ids[i] = d.id
	}
	return ids
}

// history is eleven deliveries where four share one moment and three another,
// with fractions of a second, so a page boundary falls inside a tie.
var history = []pagedDelivery{
	{"msg_a01", 0, webhook.DeliveryDelivered},
	{"msg_a02", 1500 * time.Millisecond, webhook.DeliveryFailed},
	{"msg_a03", 1500 * time.Millisecond, webhook.DeliveryDelivered},
	{"msg_a04", 1500 * time.Millisecond, webhook.DeliveryPending},
	{"msg_a05", 1500 * time.Millisecond, webhook.DeliveryDelivered},
	{"msg_a06", 2*time.Second + 250*time.Microsecond, webhook.DeliveryFailed},
	{"msg_a07", 3 * time.Second, webhook.DeliveryDelivered},
	{"msg_a08", 3 * time.Second, webhook.DeliveryPending},
	{"msg_a09", 3 * time.Second, webhook.DeliveryDelivered},
	{"msg_a10", 4*time.Second + 123456789*time.Nanosecond, webhook.DeliveryProcessing},
	{"msg_a11", time.Hour, webhook.DeliveryDelivered},
}

// TestPagingTheDeliveriesReadsEveryOneOnceNewestFirst: an API that lists
// the deliveries of the whole retention period pages through them, and a
// page boundary inside deliveries recorded at the same moment must neither
// repeat one nor skip one.
func TestPagingTheDeliveriesReadsEveryOneOnceNewestFirst(t *testing.T) {
	t.Parallel()
	w := pagingWorld(t, history)
	want := newestFirst(history, nil)
	for _, limit := range []int{1, 2, 3, 4, 11, 50} {
		got, pages := readAll(t, w, webhook.DeliveryPageQuery{Limit: limit})
		if !slices.Equal(got, want) {
			t.Fatalf("limit %d read\n%v\nwant\n%v", limit, got, want)
		}
		if wantPages := (len(want) + limit - 1) / limit; pages != wantPages {
			t.Fatalf("limit %d took %d pages, want %d: the last full page must not point at an empty one", limit, pages, wantPages)
		}
	}
}

// TestADeliveryRecordedWhilePagingDoesNotMoveThePages: an offset shifts every
// row when a new delivery arrives between two pages; the cursor does not.
func TestADeliveryRecordedWhilePagingDoesNotMoveThePages(t *testing.T) {
	t.Parallel()
	w := pagingWorld(t, history)
	ctx := context.Background()
	first, err := w.module.EndpointService().DeliveriesPage(ctx, manager(tenant), "ep_pages", webhook.DeliveryPageQuery{Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.module.Send(ctx, dispatch(tenant), "ep_pages", webhook.Message{ID: "msg_late", Event: "invoice.paid", Body: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, d := range first.Deliveries {
		got = append(got, d.ID)
	}
	rest, _ := readAll(t, w, webhook.DeliveryPageQuery{Limit: 4, After: first.Next})
	got = append(got, rest...)
	if want := newestFirst(history, nil); !slices.Equal(got, want) {
		t.Fatalf("read\n%v\nwant\n%v", got, want)
	}
}

// TestThePeriodKeepsItsStartAndLeavesItsEnd: CreatedAfter is inclusive and
// CreatedBefore exclusive, so consecutive periods cover every delivery once.
func TestThePeriodKeepsItsStartAndLeavesItsEnd(t *testing.T) {
	t.Parallel()
	w := pagingWorld(t, history)
	from, to := epoch.Add(1500*time.Millisecond), epoch.Add(3*time.Second)
	got, _ := readAll(t, w, webhook.DeliveryPageQuery{CreatedAfter: &from, CreatedBefore: &to, Limit: 2})
	want := newestFirst(history, func(d pagedDelivery) bool { return d.at >= 1500*time.Millisecond && d.at < 3*time.Second })
	if !slices.Equal(got, want) {
		t.Fatalf("[%v, %v) read %v, want %v", from, to, got, want)
	}

	// A period given in another zone is the same instant.
	local := to.In(time.FixedZone("BRT", -3*60*60))
	got, _ = readAll(t, w, webhook.DeliveryPageQuery{CreatedAfter: &local, Limit: 3})
	want = newestFirst(history, func(d pagedDelivery) bool { return d.at >= 3*time.Second })
	if !slices.Equal(got, want) {
		t.Fatalf("from %v read %v, want %v", local, got, want)
	}
}

// TestTheStatusFilterPagesOnlyThatState: the filter is applied in the query,
// so a page is full of the state asked for and the pages still end.
func TestTheStatusFilterPagesOnlyThatState(t *testing.T) {
	t.Parallel()
	w := pagingWorld(t, history)
	for _, status := range []string{webhook.DeliveryDelivered, webhook.DeliveryFailed, webhook.DeliveryPending, webhook.DeliveryProcessing} {
		got, pages := readAll(t, w, webhook.DeliveryPageQuery{Status: status, Limit: 2})
		want := newestFirst(history, func(d pagedDelivery) bool { return d.status == status })
		if !slices.Equal(got, want) {
			t.Fatalf("%s read %v, want %v", status, got, want)
		}
		if wantPages := max(1, (len(want)+1)/2); pages != wantPages {
			t.Fatalf("%s took %d pages, want %d", status, pages, wantPages)
		}
	}

	from, to := epoch.Add(time.Second), epoch.Add(time.Hour)
	got, _ := readAll(t, w, webhook.DeliveryPageQuery{Status: webhook.DeliveryDelivered, CreatedAfter: &from, CreatedBefore: &to, Limit: 1})
	want := newestFirst(history, func(d pagedDelivery) bool {
		return d.status == webhook.DeliveryDelivered && d.at >= time.Second && d.at < time.Hour
	})
	if !slices.Equal(got, want) {
		t.Fatalf("delivered within the period read %v, want %v", got, want)
	}
}

// TestAnEmptyPeriodIsAnEmptyPageWithoutANext: nothing found is an empty list
// for the API to render, not nil and not an error.
func TestAnEmptyPeriodIsAnEmptyPageWithoutANext(t *testing.T) {
	t.Parallel()
	w := pagingWorld(t, history)
	from := epoch.Add(48 * time.Hour)
	page, err := w.module.EndpointService().DeliveriesPage(context.Background(), manager(tenant), "ep_pages", webhook.DeliveryPageQuery{CreatedAfter: &from})
	if err != nil {
		t.Fatal(err)
	}
	if page.Deliveries == nil || len(page.Deliveries) != 0 || page.Next != "" {
		t.Fatalf("page = %+v, want an empty, non-nil list and no next", page)
	}
}

// TestACursorThisListingDidNotReturnIsAValidationError: a cursor someone
// edited is the client's mistake, answered as one, never a server error.
func TestACursorThisListingDidNotReturnIsAValidationError(t *testing.T) {
	t.Parallel()
	w := pagingWorld(t, history[:2])
	for _, cursor := range []string{
		"not base64 at all!",
		"bm8tc2VwYXJhdG9y",             // "no-separator"
		"bm90LWEtdGltZXxtc2dfYTAx",     // "not-a-time|msg_a01"
		"MjAyMy0xMS0xNFQyMjoxMzoyMFp8", // "2023-11-14T22:13:20Z|"
	} {
		_, err := w.module.EndpointService().DeliveriesPage(context.Background(), manager(tenant), "ep_pages", webhook.DeliveryPageQuery{After: cursor})
		var errs validation.Errors
		if !errors.As(err, &errs) || len(errs["after"]) == 0 {
			t.Fatalf("cursor %q: error = %v, want a validation error on after", cursor, err)
		}
	}
}

// TestTheDeliveriesOfAnotherTenantsEndpointAreNotFound: the endpoint is read
// in the Grant's tenant, so naming another tenant's endpoint finds nothing.
func TestTheDeliveriesOfAnotherTenantsEndpointAreNotFound(t *testing.T) {
	t.Parallel()
	w := pagingWorld(t, history[:3])
	ctx := context.Background()
	if _, err := w.module.EndpointService().Import(ctx, importer("globex"), webhook.ImportRequest{
		ID: "ep_globex",
		EndpointRequest: webhook.EndpointRequest{
			Name: "Globex", URL: "https://globex.example/hooks", Events: []string{"*"}, Dialect: webhook.DialectStandardWebhooks, Active: true,
		},
		Secret: stdSecret,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.module.Send(ctx, dispatch("globex"), "ep_globex", webhook.Message{ID: "msg_globex", Event: "invoice.paid", Body: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	page, err := w.module.EndpointService().DeliveriesPage(ctx, manager(tenant), "ep_globex", webhook.DeliveryPageQuery{})
	if !errors.Is(err, webhook.ErrNotFound) {
		t.Fatalf("another tenant's endpoint answered %+v, %v; want ErrNotFound", page, err)
	}
	own, err := w.module.EndpointService().DeliveriesPage(ctx, manager("globex"), "ep_globex", webhook.DeliveryPageQuery{})
	if err != nil || len(own.Deliveries) != 1 || own.Deliveries[0].ID != "msg_globex" {
		t.Fatalf("its own tenant read %+v, %v; want msg_globex", own, err)
	}
}
