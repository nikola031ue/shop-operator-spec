package chain

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktypes "k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	shophubv1alpha1 "github.com/nikola031ue/shop-operator/api/v1alpha1"
	"github.com/nikola031ue/shop-operator/internal/controller"
	"github.com/nikola031ue/shop-operator/internal/shopapi"
)

const (
	testNS     = "shops"
	operatorNS = "shop-operator-system"
	// The hand-made RPC Secret.
	rpcSecretName = "shop-operator-rpc"
	rpcSecretKey  = "url"
	shopToken     = "internal-token-0123456789abcdefghijklmnopqrstu"
	shopAddrText  = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
)

// fakeShop is a shop's internal API: it records deliveries and answers 204 unless told to fail.
type fakeShop struct {
	mu         sync.Mutex
	fail       bool
	deliveries []shopapi.Delivery
	server     *httptest.Server
}

func newFakeShop(t *testing.T) *fakeShop {
	s := &fakeShop{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+shopToken || r.URL.Path != "/internal/chain" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if s.fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var d shopapi.Delivery
		if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.deliveries = append(s.deliveries, d)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *fakeShop) transfers() []shopapi.Transfer {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []shopapi.Transfer
	for _, d := range s.deliveries {
		all = append(all, d.Transfers...)
	}
	return all
}

func (s *fakeShop) last() shopapi.Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deliveries[len(s.deliveries)-1]
}

// recordingReader remembers every log query's block range.
type recordingReader struct {
	Reader
	mu     sync.Mutex
	ranges [][2]uint64
	// failing makes that call fail, as a provider outage does.
	failing string
}

func (r *recordingReader) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	if r.failing == "logs" {
		return nil, errors.New("provider down")
	}
	r.mu.Lock()
	r.ranges = append(r.ranges, [2]uint64{q.FromBlock.Uint64(), q.ToBlock.Uint64()})
	r.mu.Unlock()
	return r.Reader.FilterLogs(ctx, q)
}

func (r *recordingReader) BlockNumber(ctx context.Context) (uint64, error) {
	if r.failing == "head" {
		return 0, errors.New("provider down")
	}
	return r.Reader.BlockNumber(ctx)
}

func (r *recordingReader) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if r.failing == "header" {
		return nil, errors.New("provider down")
	}
	return r.Reader.HeaderByNumber(ctx, n)
}

type harness struct {
	a       *anvil
	tok     token
	token   common.Address
	shop    *fakeShop
	k8s     client.Client
	watcher *Watcher
	reader  *recordingReader
	wallet  ktypes.NamespacedName
}

func newHarness(t *testing.T, rangeSize uint64, withRPCSecret bool) *harness {
	t.Helper()
	a := startAnvil(t)
	tok := loadToken(t)
	tokenAddr := a.deployToken(t, tok)
	a.send(t, 1, &tokenAddr, tok.pack(t, "mint", maxMint))

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := shophubv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	wl := &shophubv1alpha1.Wallet{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-w1", Namespace: testNS, Labels: map[string]string{"shophub.io/shop": "acme"},
			// Later than every block these tests mine before they need an old one, so reading
			// starts at the confirmed head; tests of the starting point set it themselves.
			CreationTimestamp: metav1.NewTime(time.Now().Add(365 * 24 * time.Hour))},
		Spec:   shophubv1alpha1.WalletSpec{Address: shopAddrText},
		Status: shophubv1alpha1.WalletStatus{Address: shopAddrText},
	}
	objects := []client.Object{wl, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-internal", Namespace: testNS},
		Data:       map[string][]byte{"token": []byte(shopToken)},
	}}
	endpoint := a.endpoint
	if withRPCSecret {
		objects = append(objects, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: rpcSecretName, Namespace: operatorNS},
			Data:       map[string][]byte{rpcSecretKey: []byte(endpoint)},
		})
	}
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&shophubv1alpha1.Wallet{}).Build()

	shop := newFakeShop(t)
	shops := shopapi.NewHTTPClient()
	shops.BaseURL = func(shopapi.Shop) string { return shop.server.URL }

	payments := controller.DefaultPayments(operatorNS)
	payments.TokenAddress = tokenAddr.Hex()
	payments.ChainID = 31337 // Anvil's chain id (startAnvil)
	payments.Confirmations = 3
	payments.LogsBlockRange = rangeSize
	h := &harness{a: a, tok: tok, token: tokenAddr, shop: shop, k8s: k8s,
		wallet: ktypes.NamespacedName{Namespace: testNS, Name: "acme-w1"}}
	h.watcher = &Watcher{
		Client: k8s, APIReader: k8s, Shops: shops, Log: logr.Discard(),
		Config: controller.Config{WatchNamespace: testNS, Payments: payments},
		Dial: func(ctx context.Context, endpoint string) (Reader, error) {
			r, err := DialEthclient(ctx, endpoint)
			h.reader = &recordingReader{Reader: r}
			return h.reader, err
		},
	}
	return h
}

func (h *harness) pay(t *testing.T, value int64) common.Hash {
	t.Helper()
	r := h.a.send(t, 1, &h.token, h.tok.pack(t, "transfer", common.HexToAddress(shopAddrText), big.NewInt(value)))
	return r.TxHash
}

func (h *harness) mine(t *testing.T, n int) {
	t.Helper()
	if err := h.a.client.Client().Call(nil, "anvil_mine", n); err != nil {
		t.Fatalf("anvil_mine: %v", err)
	}
}

func (h *harness) head(t *testing.T) uint64 {
	t.Helper()
	n, err := h.a.client.BlockNumber(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (h *harness) payments(t *testing.T) shophubv1alpha1.WalletPayments {
	t.Helper()
	var wl shophubv1alpha1.Wallet
	if err := h.k8s.Get(context.Background(), h.wallet, &wl); err != nil {
		t.Fatal(err)
	}
	if wl.Status.Payments == nil {
		return shophubv1alpha1.WalletPayments{}
	}
	return *wl.Status.Payments
}

// A transfer is delivered once, only after the confirmations, with its block time and value;
// progress is delivered on later passes without repeating it (research R2, R3).
func TestWatcherDeliversConfirmedTransfersOnce(t *testing.T) {
	h := newHarness(t, 10, true)
	ctx := context.Background()
	h.mine(t, 5)

	h.watcher.Pass(ctx) // starts the Wallet at head − 3
	start := h.payments(t).ScannedThroughBlock
	if want := int64(h.head(t) - 3); start != want {
		t.Fatalf("cursor starts at %d, want %d", start, want)
	}

	tx := h.pay(t, 11_000_000)
	paidAt := h.head(t)
	h.mine(t, 2) // only 2 blocks after: not confirmed
	h.watcher.Pass(ctx)
	if got := h.shop.transfers(); len(got) != 0 {
		t.Fatalf("delivered before 3 confirmations: %+v", got)
	}

	h.mine(t, 1)
	h.watcher.Pass(ctx)
	got := h.shop.transfers()
	if len(got) != 1 {
		t.Fatalf("transfers = %+v", got)
	}
	tr := got[0]
	if tr.Tx != tx.Hex() || tr.Block != paidAt || tr.Value != "11000000" || tr.To != shopAddrText || tr.From != h.a.addrs[1].Hex() {
		t.Fatalf("transfer = %+v", tr)
	}
	if tr.BlockTime.IsZero() || h.shop.last().SeenThrough.Block != paidAt || h.shop.last().Address != shopAddrText {
		t.Fatalf("delivery = %+v", h.shop.last())
	}
	if p := h.payments(t); p.ScannedThroughBlock != int64(paidAt) || p.ScannedThroughTime == nil || p.LastError != "" {
		t.Fatalf("status = %+v", p)
	}

	h.mine(t, 2)
	h.watcher.Pass(ctx)
	if len(h.shop.transfers()) != 1 || h.shop.last().SeenThrough.Block != paidAt+2 {
		t.Fatalf("heartbeat must move progress without repeating the transfer: %+v", h.shop.last())
	}
}

// Catch-up after a gap pages through ranges of at most LogsBlockRange blocks (free plan limits)
// and loses nothing (FR-008, FR-020).
func TestWatcherCatchesUpInSmallRanges(t *testing.T) {
	h := newHarness(t, 2, true)
	ctx := context.Background()
	h.mine(t, 5)
	h.watcher.Pass(ctx)

	sent := make([]common.Hash, 0, 4)
	for i := range 4 {
		sent = append(sent, h.pay(t, int64(1_000_000*(i+1))))
		h.mine(t, 2)
	}
	h.mine(t, 3)
	for range 10 {
		if h.watcher.Pass(ctx) != time.Second {
			break
		}
	}

	got := h.shop.transfers()
	if len(got) != len(sent) {
		t.Fatalf("delivered %d transfers, want %d: %+v", len(got), len(sent), got)
	}
	for i, tr := range got {
		if tr.Tx != sent[i].Hex() {
			t.Fatalf("transfer %d = %s, want %s", i, tr.Tx, sent[i].Hex())
		}
	}
	for _, r := range h.reader.ranges {
		if r[1]-r[0]+1 > 2 {
			t.Fatalf("a log query covered %d blocks: %v", r[1]-r[0]+1, r)
		}
	}
	if p := h.payments(t); p.ScannedThroughBlock != int64(h.head(t)-3) {
		t.Fatalf("cursor %d, want %d", p.ScannedThroughBlock, h.head(t)-3)
	}
}

// A shop that fails keeps its Wallet's cursor and records ShopUnreachable; once it answers, the
// same range is delivered again and the error is cleared (at-least-once; the shop is idempotent).
func TestWatcherHoldsTheCursorWhileTheShopFails(t *testing.T) {
	h := newHarness(t, 10, true)
	ctx := context.Background()
	h.mine(t, 5)
	h.watcher.Pass(ctx)
	before := h.payments(t).ScannedThroughBlock

	h.shop.fail = true
	tx := h.pay(t, 5_000_000)
	h.mine(t, 3)
	h.watcher.Pass(ctx)
	p := h.payments(t)
	if p.ScannedThroughBlock != before || p.LastError != shophubv1alpha1.PaymentsReasonShopUnreachable {
		t.Fatalf("status while the shop fails = %+v (cursor was %d)", p, before)
	}

	h.shop.fail = false
	h.watcher.Pass(ctx)
	if got := h.shop.transfers(); len(got) != 1 || got[0].Tx != tx.Hex() {
		t.Fatalf("transfers after recovery = %+v", got)
	}
	if p := h.payments(t); p.LastError != "" || p.ScannedThroughBlock <= before {
		t.Fatalf("status after recovery = %+v", p)
	}
}

// Without the hand-made RPC Secret the watcher records RPCCredentialsMissing; a provider URL never
// reaches status (it carries an API key).
func TestWatcherReportsMissingCredentialsAndHidesTheURL(t *testing.T) {
	h := newHarness(t, 10, false)
	ctx := context.Background()

	h.watcher.Pass(ctx)
	if p := h.payments(t); p.LastError != shophubv1alpha1.PaymentsReasonRPCCredentialsMissing || p.ScannedThroughBlock != 0 {
		t.Fatalf("status = %+v", p)
	}

	if err := h.k8s.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: rpcSecretName, Namespace: operatorNS},
		Data:       map[string][]byte{rpcSecretKey: []byte("http://127.0.0.1:1/v2/key-SECRET-123")},
	}); err != nil {
		t.Fatal(err)
	}
	h.watcher.Dial = DialEthclient // unreachable endpoint: dials lazily, fails on the first call
	h.watcher.Pass(ctx)
	p := h.payments(t)
	if p.LastError != shophubv1alpha1.PaymentsReasonProviderError {
		t.Fatalf("status = %+v", p)
	}
	if strings.Contains(p.LastErrorMessage, "key-SECRET") {
		t.Fatalf("the provider URL leaked into status: %q", p.LastErrorMessage)
	}
}

// An endpoint on another chain (e.g. a mainnet URL in the RPC Secret) is reported as WrongChain
// and nothing is read; the reader isn't kept, so once the endpoint is right the next pass works.
func TestWatcherRefusesAProviderOnTheWrongChain(t *testing.T) {
	h := newHarness(t, 10, true)
	ctx := context.Background()
	h.mine(t, 5)
	h.watcher.Config.Payments.ChainID = 424242 // any id but Anvil's 31337

	h.watcher.Pass(ctx)
	p := h.payments(t)
	if p.LastError != shophubv1alpha1.PaymentsReasonWrongChain || p.ScannedThroughBlock != 0 {
		t.Fatalf("status on the wrong chain = %+v", p)
	}
	if !strings.Contains(p.LastErrorMessage, "31337") || !strings.Contains(p.LastErrorMessage, "424242") {
		t.Fatalf("the message should name both chain ids: %q", p.LastErrorMessage)
	}
	if strings.Contains(p.LastErrorMessage, h.a.endpoint) {
		t.Fatalf("the provider URL leaked into status: %q", p.LastErrorMessage)
	}
	if len(h.reader.ranges) != 0 {
		t.Fatalf("logs were read from the wrong chain: %v", h.reader.ranges)
	}

	h.watcher.Config.Payments.ChainID = 31337
	h.watcher.Pass(ctx)
	if p := h.payments(t); p.LastError != "" || p.ScannedThroughBlock != int64(h.head(t)-3) {
		t.Fatalf("status once the chain is right = %+v", p)
	}
}

// A read position above the head (written against another chain) is an error, not a wait: the
// Wallet reports CursorAheadOfChain, keeps its value, gets no deliveries, and restarts at the
// confirmed head once an admin clears status.payments. Left alone it clears itself once the chain
// passes the position (TestWatcherClearsAReadPositionAboveTheHeadOnceTheChainPassesIt).
func TestWatcherReportsAReadPositionAboveTheHead(t *testing.T) {
	h := newHarness(t, 10, true)
	ctx := context.Background()
	h.mine(t, 5)
	h.watcher.Pass(ctx)

	ahead := int64(h.head(t) + 1000)
	var wl shophubv1alpha1.Wallet
	if err := h.k8s.Get(ctx, h.wallet, &wl); err != nil {
		t.Fatal(err)
	}
	wl.Status.Payments.ScannedThroughBlock = ahead
	if err := h.k8s.Status().Update(ctx, &wl); err != nil {
		t.Fatal(err)
	}
	h.pay(t, 7_000_000)
	h.mine(t, 3)

	h.watcher.Pass(ctx)
	p := h.payments(t)
	if p.LastError != shophubv1alpha1.PaymentsReasonCursorAheadOfChain || p.ScannedThroughBlock != ahead {
		t.Fatalf("status with the read position above the head = %+v", p)
	}
	if !strings.Contains(p.LastErrorMessage, "above the chain head") {
		t.Fatalf("message = %q", p.LastErrorMessage)
	}
	if got := h.shop.transfers(); len(got) != 0 {
		t.Fatalf("delivered while the read position is wrong: %+v", got)
	}

	if err := h.k8s.Get(ctx, h.wallet, &wl); err != nil {
		t.Fatal(err)
	}
	wl.Status.Payments = nil
	if err := h.k8s.Status().Update(ctx, &wl); err != nil {
		t.Fatal(err)
	}
	h.watcher.Pass(ctx)
	if p := h.payments(t); p.LastError != "" || p.ScannedThroughBlock != int64(h.head(t)-3) {
		t.Fatalf("status after clearing = %+v", p)
	}
}

// Left alone, CursorAheadOfChain clears itself, but only once a confirmed block above the position
// is read, not as soon as the head reaches it.
func TestWatcherClearsAReadPositionAboveTheHeadOnceTheChainPassesIt(t *testing.T) {
	h := newHarness(t, 10, true)
	ctx := context.Background()
	h.mine(t, 5)
	h.watcher.Pass(ctx)

	ahead := h.head(t) + 5
	var wl shophubv1alpha1.Wallet
	if err := h.k8s.Get(ctx, h.wallet, &wl); err != nil {
		t.Fatal(err)
	}
	wl.Status.Payments.ScannedThroughBlock = int64(ahead)
	if err := h.k8s.Status().Update(ctx, &wl); err != nil {
		t.Fatal(err)
	}
	for h.head(t) < ahead+3 { // 3 confirmations: the position itself is confirmed, nothing above it is
		h.watcher.Pass(ctx)
		if p := h.payments(t); p.LastError != shophubv1alpha1.PaymentsReasonCursorAheadOfChain || p.ScannedThroughBlock != int64(ahead) {
			t.Fatalf("status at head %d = %+v", h.head(t), p)
		}
		h.mine(t, 1)
	}
	h.watcher.Pass(ctx)
	if p := h.payments(t); p.LastError != shophubv1alpha1.PaymentsReasonCursorAheadOfChain {
		t.Fatalf("status with nothing above the position confirmed = %+v", p)
	}

	h.mine(t, 1)
	h.watcher.Pass(ctx)
	if p := h.payments(t); p.LastError != "" || p.ScannedThroughBlock != int64(ahead+1) {
		t.Fatalf("status once the chain passed the position = %+v", p)
	}
}

// setCreated moves the Wallet's creation time.
func (h *harness) setCreated(t *testing.T, at time.Time) {
	t.Helper()
	ctx := context.Background()
	var wl shophubv1alpha1.Wallet
	if err := h.k8s.Get(ctx, h.wallet, &wl); err != nil {
		t.Fatal(err)
	}
	wl.CreationTimestamp = metav1.NewTime(at)
	if err := h.k8s.Update(ctx, &wl); err != nil {
		t.Fatal(err)
	}
}

// headTime is the time of the newest block.
func (h *harness) headTime(t *testing.T) time.Time {
	t.Helper()
	hd, err := h.a.client.HeaderByNumber(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return blockTime(hd)
}

// later mines one block that far after the newest one.
func (h *harness) later(t *testing.T, by time.Duration) {
	t.Helper()
	if err := h.a.client.Client().Call(nil, "evm_increaseTime", int(by.Seconds())); err != nil {
		t.Fatal(err)
	}
	h.mine(t, 1)
}

// SC-004 on a new Wallet (K-6): the provider is down from the Wallet's creation until after a
// payment, so the first read comes late; it still starts before the creation and loses nothing.
func TestWatcherStartsANewWalletBeforeItsCreation(t *testing.T) {
	h := newHarness(t, 10, false)
	ctx := context.Background()
	h.mine(t, 3)
	before := h.head(t)
	h.later(t, time.Hour)
	h.setCreated(t, h.headTime(t))
	h.watcher.Now = func() time.Time { return h.headTime(t) }

	h.watcher.Pass(ctx) // no RPC Secret: nothing can be read
	tx := h.pay(t, 11_000_000)
	h.mine(t, 50)
	if err := h.k8s.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: rpcSecretName, Namespace: operatorNS},
		Data:       map[string][]byte{rpcSecretKey: []byte(h.a.endpoint)},
	}); err != nil {
		t.Fatal(err)
	}
	h.watcher.Pass(ctx)

	if got := h.shop.transfers(); len(got) != 1 || got[0].Tx != tx.Hex() {
		t.Fatalf("transfers = %+v, want %s", got, tx.Hex())
	}
	if p := h.payments(t); p.ScannedThroughBlock != int64(h.head(t)-3) {
		t.Fatalf("status = %+v", p)
	}
	h.reader.mu.Lock()
	defer h.reader.mu.Unlock()
	if first := h.reader.ranges[0][0]; first != before+1 {
		t.Fatalf("reading started at block %d, want %d (right after the last block before the creation)", first, before+1)
	}
}

// An old Wallet read for the first time (or after status.payments was cleared) goes back at most
// maxStartLookback, so it can't use up the provider's quota.
func TestWatcherStartsAtMostTheLookbackAgo(t *testing.T) {
	h := newHarness(t, 10, true)
	ctx := context.Background()
	h.setCreated(t, time.Unix(1, 0))
	h.mine(t, 3)
	h.later(t, maxStartLookback+time.Hour)
	tooOld := h.head(t) - 1
	h.mine(t, 20)
	h.watcher.Now = func() time.Time { return h.headTime(t) }

	h.watcher.Pass(ctx)

	if first := h.reader.ranges[0][0]; first != tooOld+1 {
		t.Fatalf("reading started at block %d, want %d", first, tooOld+1)
	}
}

// A second shop and Wallet next to the harness's own.
func (h *harness) addShop(t *testing.T, name, address string) (*fakeShop, func() shophubv1alpha1.WalletPayments) {
	t.Helper()
	ctx := context.Background()
	wl := &shophubv1alpha1.Wallet{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-w1", Namespace: testNS, Labels: map[string]string{"shophub.io/shop": name},
			CreationTimestamp: metav1.NewTime(time.Now().Add(365 * 24 * time.Hour))},
		Spec:   shophubv1alpha1.WalletSpec{Address: address},
		Status: shophubv1alpha1.WalletStatus{Address: address},
	}
	if err := h.k8s.Create(ctx, wl); err != nil {
		t.Fatal(err)
	}
	wl.Status.Address = address
	if err := h.k8s.Status().Update(ctx, wl); err != nil {
		t.Fatal(err)
	}
	if err := h.k8s.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-internal", Namespace: testNS},
		Data: map[string][]byte{"token": []byte(shopToken)}}); err != nil {
		t.Fatal(err)
	}
	shop := newFakeShop(t)
	c := shopapi.NewHTTPClient()
	c.BaseURL = func(s shopapi.Shop) string {
		if s.Name == name {
			return shop.server.URL
		}
		return h.shop.server.URL
	}
	h.watcher.Shops = c
	return shop, func() shophubv1alpha1.WalletPayments {
		var got shophubv1alpha1.Wallet
		if err := h.k8s.Get(ctx, ktypes.NamespacedName{Namespace: testNS, Name: name + "-w1"}, &got); err != nil {
			t.Fatal(err)
		}
		return *got.Status.Payments
	}
}

const otherAddr = "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"

// K-9: a shop that has failed for longer than one pass reads (300 blocks) holds up no other shop,
// doesn't make the watcher hurry, and catches up completely once it answers.
func TestWatcherKeepsOtherShopsGoingWhileOneFailsForLong(t *testing.T) {
	h := newHarness(t, 10, true)
	ctx := context.Background()
	broken, brokenPayments := h.addShop(t, "broken", otherAddr)
	h.mine(t, 5)
	h.watcher.Pass(ctx)
	stuck := brokenPayments().ScannedThroughBlock

	broken.fail = true
	other := common.HexToAddress(otherAddr)
	lost := h.a.send(t, 1, &h.token, h.tok.pack(t, "transfer", other, big.NewInt(3_000_000))).TxHash
	for range 10 {
		h.mine(t, 50)
		h.watcher.Pass(ctx)
	}
	tx := h.pay(t, 11_000_000)
	h.mine(t, 3)
	if wait := h.watcher.Pass(ctx); wait != h.watcher.Config.Payments.PollInterval {
		t.Fatalf("the next pass is in %s although only a failing shop is behind", wait)
	}
	if got := h.shop.transfers(); len(got) != 1 || got[0].Tx != tx.Hex() {
		t.Fatalf("the healthy shop got %+v, want %s", got, tx.Hex())
	}
	if p := h.payments(t); p.ScannedThroughBlock != int64(h.head(t)-3) || p.LastError != "" {
		t.Fatalf("healthy status = %+v at head %d", p, h.head(t))
	}
	if p := brokenPayments(); p.ScannedThroughBlock != stuck || p.LastError != shophubv1alpha1.PaymentsReasonShopUnreachable {
		t.Fatalf("broken status = %+v, want position %d", p, stuck)
	}

	broken.fail = false
	for range 5 {
		h.watcher.Pass(ctx)
	}
	if got := broken.transfers(); len(got) != 1 || got[0].Tx != lost.Hex() {
		t.Fatalf("the broken shop got %+v after recovery, want %s", got, lost.Hex())
	}
	if p := brokenPayments(); p.ScannedThroughBlock != int64(h.head(t)-3) || p.LastError != "" {
		t.Fatalf("broken status after recovery = %+v", p)
	}
}

// A shop that answers again after a long outage catches up over several passes; the others get
// their payments in the first of them.
func TestWatcherReadsTheHeadBeforeALongCatchUp(t *testing.T) {
	h := newHarness(t, 2, true) // 60 blocks per pass
	ctx := context.Background()
	slow, slowPayments := h.addShop(t, "slow", otherAddr)
	h.mine(t, 5)
	h.watcher.Pass(ctx)
	slow.fail = true
	for range 6 {
		h.mine(t, 50)
		h.watcher.Pass(ctx)
	}
	slow.fail = false
	tx := h.pay(t, 11_000_000)
	h.mine(t, 3)

	if wait := h.watcher.Pass(ctx); wait != time.Second {
		t.Fatalf("the next pass is in %s, want 1s while a shop catches up", wait)
	}
	if got := h.shop.transfers(); len(got) != 1 || got[0].Tx != tx.Hex() {
		t.Fatalf("transfers = %+v, want %s", got, tx.Hex())
	}
	if p := slowPayments(); p.ScannedThroughBlock >= int64(h.head(t)-3) {
		t.Fatalf("the slow shop already caught up (%+v): this test proves nothing", p)
	}
}

// G-6: a restarted operator (a new Watcher) resumes from the stored position.
func TestWatcherResumesFromTheStoredPositionAfterARestart(t *testing.T) {
	h := newHarness(t, 10, true)
	ctx := context.Background()
	h.mine(t, 5)
	h.watcher.Pass(ctx)
	tx := h.pay(t, 11_000_000)
	h.mine(t, 100)

	old := h.watcher
	restarted := &Watcher{Client: old.Client, APIReader: old.APIReader, Shops: old.Shops, Log: old.Log,
		Config: old.Config, Dial: old.Dial}
	restarted.Pass(ctx)

	if got := h.shop.transfers(); len(got) != 1 || got[0].Tx != tx.Hex() {
		t.Fatalf("transfers = %+v, want %s", got, tx.Hex())
	}
	if p := h.payments(t); p.ScannedThroughBlock != int64(h.head(t)-3) {
		t.Fatalf("status = %+v", p)
	}
}

// G-7: a provider that fails after it worked holds the position, whichever call fails, and the
// payment made meanwhile is delivered once it works again.
func TestWatcherHoldsThePositionWhileTheProviderFails(t *testing.T) {
	for _, call := range []string{"head", "logs", "header"} {
		t.Run(call, func(t *testing.T) {
			h := newHarness(t, 10, true)
			ctx := context.Background()
			h.mine(t, 5)
			h.watcher.Pass(ctx)
			before := h.payments(t).ScannedThroughBlock

			h.reader.failing = call
			tx := h.pay(t, 11_000_000)
			h.mine(t, 20)
			for i := range 2 {
				poll := h.watcher.Config.Payments.PollInterval
				if wait := h.watcher.Pass(ctx); wait != poll*time.Duration(i+1) {
					t.Fatalf("failing pass %d: next pass in %s", i, wait)
				}
			}
			if p := h.payments(t); p.ScannedThroughBlock != before || p.LastError != shophubv1alpha1.PaymentsReasonProviderError {
				t.Fatalf("status while the provider fails = %+v (position was %d)", p, before)
			}

			h.reader.failing = ""
			h.watcher.Pass(ctx)
			if got := h.shop.transfers(); len(got) != 1 || got[0].Tx != tx.Hex() {
				t.Fatalf("transfers = %+v, want %s", got, tx.Hex())
			}
			if p := h.payments(t); p.ScannedThroughBlock != int64(h.head(t)-3) || p.LastError != "" {
				t.Fatalf("status after recovery = %+v", p)
			}
		})
	}
}
