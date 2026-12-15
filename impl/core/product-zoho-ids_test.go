package core

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
	"zohoclient/internal/database/sql"
)

type shopProduct struct {
	id     int64
	uid    string
	name   string
	zohoID string
}

// shopRepo keeps oc_product in memory: the order transaction fails the way MySQL does when a line
// names a Zoho id no product carries.
type shopRepo struct {
	Repository
	mu       sync.Mutex
	products []*shopProduct
	listErr  error
	txCalls  int
}

func (r *shopRepo) ProductsWithoutZohoID() ([]sql.ProductWithoutZohoID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listErr != nil {
		return nil, r.listErr
	}
	var out []sql.ProductWithoutZohoID
	for _, p := range r.products {
		if p.uid != "" && p.zohoID == "" {
			out = append(out, sql.ProductWithoutZohoID{ID: p.id, UID: p.uid, Name: p.name})
		}
	}
	return out, nil
}

func (r *shopRepo) UpdateProductZohoId(uid, zohoID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.products {
		if p.uid == uid {
			p.zohoID = zohoID
		}
	}
	return nil
}

func (r *shopRepo) UpdateOrderWithTransaction(tx sql.OrderUpdateTransaction) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.txCalls++
	for _, item := range tx.Items {
		found := false
		for _, p := range r.products {
			if p.zohoID == item.ZohoID {
				found = true
				break
			}
		}
		if !found {
			return &entity.ProductNotFoundError{ZohoID: item.ZohoID}
		}
	}
	return nil
}

// fakeProdRepo answers from a uid → Zoho id map; a uid in fail answers with a transport error.
type fakeProdRepo struct {
	mu    sync.Mutex
	ids   map[string]string
	fail  map[string]bool
	calls []string
}

func (f *fakeProdRepo) GetProductZohoID(uid string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, uid)
	if f.fail[uid] {
		return "", errors.New("send request: connection refused")
	}
	if id, ok := f.ids[uid]; ok {
		return id, nil
	}
	return "", entity.ErrProductNotInRepo
}

type namesZoho struct {
	Zoho
	rows []entity.ZohoOrderedItemRow
}

func (z *namesZoho) GetOrder(string) (*entity.ZohoOrderRecord, error) {
	return &entity.ZohoOrderRecord{OrderedItems: z.rows}, nil
}

func newFillCore(repo Repository, prod ProductRepository, zoho Zoho) *Core {
	return &Core{
		log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		site:         config.DefaultSiteSettings(),
		repo:         repo,
		prodRepo:     prod,
		zoho:         zoho,
		fillInterval: time.Hour,
		fillSem:      make(chan struct{}, 1),
		fillMisses:   make(map[string]time.Time),
	}
}

func TestFillProductZohoIDs(t *testing.T) {
	tests := []struct {
		name      string
		products  []*shopProduct
		repoIDs   map[string]string
		repoFail  map[string]bool
		misses    map[string]time.Duration // uid → how long ago the last lookup missed
		opts      productFillOptions
		want      productFillStats
		wantCalls []string
		wantZoho  map[int64]string
	}{
		{
			name: "fills what the repository knows, counts the rest",
			products: []*shopProduct{
				{id: 1, uid: "u1", name: "DARK Pro Base 16, 30 мл"},
				{id: 2, uid: "u2", name: "Unknown"},
				{id: 3, uid: "u3", name: "Broken"},
				{id: 4, uid: "u4", name: "Synced", zohoID: "Z4"},
				{id: 5, uid: "", name: "No uid"},
			},
			repoIDs:   map[string]string{"u1": "739178000001542296"},
			repoFail:  map[string]bool{"u3": true},
			want:      productFillStats{Candidates: 3, Checked: 3, Filled: 1, NotFound: 1, Failed: 1},
			wantCalls: []string{"u1", "u2", "u3"},
			wantZoho:  map[int64]string{1: "739178000001542296", 2: "", 3: "", 4: "Z4"},
		},
		{
			name: "one lookup per uid shared by several products",
			products: []*shopProduct{
				{id: 1, uid: "u1", name: "A"},
				{id: 2, uid: "u1", name: "A copy"},
			},
			repoIDs:   map[string]string{"u1": "Z1"},
			want:      productFillStats{Candidates: 2, Checked: 1, Filled: 1},
			wantCalls: []string{"u1"},
			wantZoho:  map[int64]string{1: "Z1", 2: "Z1"},
		},
		{
			name: "recent misses skipped, except a product named first",
			products: []*shopProduct{
				{id: 1, uid: "u1", name: "Recent miss"},
				{id: 2, uid: "u2", name: "Old miss"},
				{id: 3, uid: "u3", name: "  dark PRO base 16,  30 мл "},
			},
			repoIDs: map[string]string{"u3": "Z3"},
			misses:  map[string]time.Duration{"u1": time.Minute, "u2": 2 * time.Hour, "u3": time.Minute},
			opts: productFillOptions{
				skipMissesFor: time.Hour,
				first:         map[string]bool{normalizeProductName("DARK Pro Base 16, 30 мл"): true},
			},
			want:      productFillStats{Candidates: 3, Checked: 2, Filled: 1, NotFound: 1, Skipped: 1},
			wantCalls: []string{"u3", "u2"},
			wantZoho:  map[int64]string{3: "Z3"},
		},
		{
			name: "background pass rechecks every miss",
			products: []*shopProduct{
				{id: 1, uid: "u1", name: "Recent miss"},
			},
			repoIDs:   map[string]string{"u1": "Z1"},
			misses:    map[string]time.Duration{"u1": time.Minute},
			want:      productFillStats{Candidates: 1, Checked: 1, Filled: 1},
			wantCalls: []string{"u1"},
			wantZoho:  map[int64]string{1: "Z1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &shopRepo{products: tt.products}
			prod := &fakeProdRepo{ids: tt.repoIDs, fail: tt.repoFail}
			c := newFillCore(repo, prod, nil)
			for uid, ago := range tt.misses {
				c.fillMisses[uid] = time.Now().Add(-ago)
			}

			got, err := c.fillProductZohoIDs(context.Background(), tt.opts)
			if err != nil {
				t.Fatalf("fill: %v", err)
			}
			if got != tt.want {
				t.Errorf("stats = %+v, want %+v", got, tt.want)
			}
			if strings.Join(prod.calls, ",") != strings.Join(tt.wantCalls, ",") {
				t.Errorf("lookups = %v, want %v", prod.calls, tt.wantCalls)
			}
			for _, p := range repo.products {
				if want, ok := tt.wantZoho[p.id]; ok && p.zohoID != want {
					t.Errorf("product %d zoho_id = %q, want %q", p.id, p.zohoID, want)
				}
			}
			if _, ok := c.fillMisses["u1"]; ok && tt.want.Filled > 0 && tt.repoIDs["u1"] != "" {
				t.Errorf("a filled uid is still recorded as a miss")
			}
		})
	}
}

func TestFillProductZohoIDs_RateLimited(t *testing.T) {
	repo := &shopRepo{products: []*shopProduct{{id: 1, uid: "u1"}, {id: 2, uid: "u2"}, {id: 3, uid: "u3"}}}
	c := newFillCore(repo, &fakeProdRepo{}, nil)
	c.fillRate = 20 // 50ms between lookups

	started := time.Now()
	stats, err := c.fillProductZohoIDs(context.Background(), productFillOptions{})
	if err != nil {
		t.Fatalf("fill: %v", err)
	}
	if stats.Checked != 3 {
		t.Fatalf("checked = %d, want 3", stats.Checked)
	}
	if took := time.Since(started); took < 100*time.Millisecond {
		t.Errorf("3 lookups at 20/s took %v, want at least 100ms", took)
	}
}

func TestFillProductZohoIDs_WaitsForRunningPassWithinItsContext(t *testing.T) {
	c := newFillCore(&shopRepo{}, &fakeProdRepo{}, nil)
	c.fillSem <- struct{}{} // a pass is running

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.fillProductZohoIDs(ctx, productFillOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}

// TestApplyWithProductFill pins order 200101 (Tff57690e): a manager added «DARK Pro Base 16,
// 30 мл» in Zoho, a product never ordered on the site, so no oc_product row carried its Zoho id
// and the whole update was refused.
func TestApplyWithProductFill(t *testing.T) {
	const (
		baseZoho = "739178000001542296"
		baseUID  = "c863d5ed-04bc-11ec-b755-00155d018000"
		baseName = "DARK Pro Base 16, 30 мл"
	)
	tests := []struct {
		name        string
		repoIDs     map[string]string
		wantErr     bool
		wantErrText []string
		wantTx      int
		wantLookups int
	}{
		{
			name:        "missing id filled, update applied on the retry",
			repoIDs:     map[string]string{baseUID: baseZoho},
			wantTx:      2,
			wantLookups: 1,
		},
		{
			name:        "repository has no id either: error names the product",
			repoIDs:     map[string]string{},
			wantErr:     true,
			wantErrText: []string{baseZoho, baseName},
			wantTx:      2,
			wantLookups: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &shopRepo{products: []*shopProduct{
				{id: 10, uid: "known", name: "Known", zohoID: "Z10"},
				{id: 11, uid: baseUID, name: baseName},
			}}
			prod := &fakeProdRepo{ids: tt.repoIDs}
			zoho := &namesZoho{rows: []entity.ZohoOrderedItemRow{
				{Product: entity.ZohoProduct{ID: "Z10", Name: "Known"}},
				{Product: entity.ZohoProduct{ID: baseZoho, Name: baseName}},
			}}
			c := newFillCore(repo, prod, zoho)

			tx := sql.OrderUpdateTransaction{OrderID: 200101, Items: []sql.OrderProductData{
				{ZohoID: "Z10", Quantity: 1}, {ZohoID: baseZoho, Quantity: 1},
			}}
			err := c.applyWithProductFill(c.log, tx, "739178000099999999")

			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			for _, s := range tt.wantErrText {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not mention %q", err, s)
				}
			}
			if tt.wantErr {
				var nf *entity.ProductNotFoundError
				if !errors.As(err, &nf) {
					t.Errorf("error does not wrap ProductNotFoundError: %v", err)
				}
			}
			if repo.txCalls != tt.wantTx {
				t.Errorf("transactions = %d, want %d", repo.txCalls, tt.wantTx)
			}
			if len(prod.calls) != tt.wantLookups {
				t.Errorf("lookups = %d, want %d", len(prod.calls), tt.wantLookups)
			}
		})
	}
}

func TestApplyWithProductFill_OtherErrorsNotRetried(t *testing.T) {
	repo := &failingTxRepo{err: errors.New("commit transaction: deadlock")}
	prod := &fakeProdRepo{}
	c := newFillCore(repo, prod, nil)

	err := c.applyWithProductFill(c.log, sql.OrderUpdateTransaction{OrderID: 1}, "Z")
	if err == nil || repo.txCalls != 1 || len(prod.calls) != 0 {
		t.Fatalf("err = %v, tx = %d, lookups = %d; want the error, 1 tx, no lookups", err, repo.txCalls, len(prod.calls))
	}
}

type failingTxRepo struct {
	Repository
	err     error
	txCalls int
}

func (r *failingTxRepo) UpdateOrderWithTransaction(sql.OrderUpdateTransaction) error {
	r.txCalls++
	return r.err
}
