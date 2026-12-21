package pgx_test

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/arandu-io/hesape/auth"
	"github.com/arandu-io/hesape/webhook"
)

// TestPagingTheDeliveriesOnPostgresReadsEveryOneOnce: PostgreSQL keeps a
// timestamp to the microsecond and compares text under the database's
// collation, so the cursor has to carry the created_at the column holds and
// the order and the comparison of the ids have to be the server's. Deliveries
// recorded at the same instant, and at instants finer than a microsecond,
// page with no row repeated or skipped, filtered by period and state.
func TestPagingTheDeliveriesOnPostgresReadsEveryOneOnce(t *testing.T) {
	db, conn := webhookServer(t)
	ctx := context.Background()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(target.Close)

	epoch := time.Unix(1_700_000_000, 0).UTC()
	var mu sync.Mutex
	now := epoch
	module := newWebhookModule(t, db, webhook.Server{HTTPClient: target.Client(), Now: func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}})
	for _, m := range module.Migrations() {
		if err := m.Up(ctx, conn); err != nil {
			t.Fatalf("applying %s: %v", m.GetName(), err)
		}
	}
	endpoint, _, err := module.EndpointService().Create(ctx, webhookManager(), webhook.EndpointRequest{
		Name: "Billing", URL: target.URL + "/hooks", Events: []string{"*"}, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	type recorded struct {
		id     string
		at     time.Duration
		status string
	}
	// Mixed case and a digit after a letter: a collation that is not the
	// bytes' order sorts these differently from Go, and the test must not
	// care.
	history := []recorded{
		{"msg_A1", 0, webhook.DeliveryDelivered},
		{"msg_b2", 1500 * time.Millisecond, webhook.DeliveryFailed},
		{"msg_B3", 1500 * time.Millisecond, webhook.DeliveryDelivered},
		{"msg_a4", 1500 * time.Millisecond, webhook.DeliveryDelivered},
		{"msg_c5", 2*time.Second + 123456789*time.Nanosecond, webhook.DeliveryFailed},
		{"msg_C6", 2*time.Second + 123456789*time.Nanosecond, webhook.DeliveryDelivered},
		{"msg_d7", 3 * time.Second, webhook.DeliveryPending},
	}
	dispatch := auth.SystemGrant(webhook.DeliveryDispatch, webhookTenant)
	for _, d := range history {
		mu.Lock()
		now = epoch.Add(d.at)
		mu.Unlock()
		if _, err := module.Send(ctx, dispatch, endpoint.ID, webhook.Message{ID: d.id, Event: "order.paid", Body: []byte(`{}`)}); err != nil {
			t.Fatalf("sending %s: %v", d.id, err)
		}
		if d.status != webhook.DeliveryPending {
			if _, err := webhook.Deliveries(db).WhereKey(d.id).Update(ctx, dispatch, map[string]any{"status": d.status}); err != nil {
				t.Fatal(err)
			}
		}
	}

	readAll := func(q webhook.DeliveryPageQuery) []string {
		t.Helper()
		var ids []string
		for pages := 0; ; pages++ {
			if pages > 50 {
				t.Fatal("the pages never ended")
			}
			page, err := module.EndpointService().DeliveriesPage(ctx, webhookManager(), endpoint.ID, q)
			if err != nil {
				t.Fatalf("reading a page: %v", err)
			}
			for _, d := range page.Deliveries {
				ids = append(ids, d.ID)
			}
			if page.Next == "" {
				return ids
			}
			q.After = page.Next
		}
	}
	// The order the server gives the whole set is the order every paging
	// must reproduce: created_at descending, then id descending under its
	// collation.
	ordered := func(keep func(recorded) bool) []string {
		var where []string
		for _, d := range history {
			if keep(d) {
				where = append(where, d.id)
			}
		}
		page, err := module.EndpointService().DeliveriesPage(ctx, webhookManager(), endpoint.ID, webhook.DeliveryPageQuery{Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, d := range page.Deliveries {
			if slices.Contains(where, d.ID) {
				ids = append(ids, d.ID)
			}
		}
		return ids
	}
	all := ordered(func(recorded) bool { return true })
	if len(all) != len(history) {
		t.Fatalf("one page of 200 read %v, want all %d", all, len(history))
	}
	when := map[string]time.Duration{}
	for _, d := range history {
		when[d.id] = d.at
	}
	for i := 1; i < len(all); i++ {
		if cmp.Compare(when[all[i-1]], when[all[i]]) < 0 {
			t.Fatalf("%s comes before the newer %s", all[i-1], all[i])
		}
	}

	for _, limit := range []int{1, 2, 3} {
		if got := readAll(webhook.DeliveryPageQuery{Limit: limit}); !slices.Equal(got, all) {
			t.Fatalf("limit %d read\n%v\nwant\n%v", limit, got, all)
		}
	}
	from, to := epoch.Add(1500*time.Millisecond), epoch.Add(3*time.Second)
	got := readAll(webhook.DeliveryPageQuery{CreatedAfter: &from, CreatedBefore: &to, Status: webhook.DeliveryDelivered, Limit: 1})
	want := ordered(func(d recorded) bool {
		return d.status == webhook.DeliveryDelivered && d.at >= 1500*time.Millisecond && d.at < 3*time.Second
	})
	if len(want) != 3 || !slices.Equal(got, want) {
		t.Fatalf("delivered in [%v, %v) read %v, want %v", from, to, got, want)
	}
}
