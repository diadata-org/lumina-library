package scrapers

import (
	"context"
	"errors"
	"math"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/diadata-org/lumina-library/contracts/curve/curvefifactory"
	curvefitwocryptooptimized "github.com/diadata-org/lumina-library/contracts/curve/curvefitwocrypto"
	"github.com/diadata-org/lumina-library/contracts/curve/curvepool"
	models "github.com/diadata-org/lumina-library/models"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestParseIndexCode_Valid(t *testing.T) {
	tests := []struct {
		code    int
		wantOut int
		wantIn  int
	}{
		{1, 0, 1},  // "01"
		{10, 1, 0}, // "10"
		{12, 1, 2}, // "12"
		{21, 2, 1}, // "21"
	}

	for _, tt := range tests {
		outIdx, inIdx, err := parseIndexCode(tt.code)
		if err != nil {
			t.Fatalf("parseIndexCode(%d) unexpected error: %v", tt.code, err)
		}
		if outIdx != tt.wantOut || inIdx != tt.wantIn {
			t.Fatalf("parseIndexCode(%d) = (%d,%d), want (%d,%d)",
				tt.code, outIdx, inIdx, tt.wantOut, tt.wantIn)
		}
	}
}

func TestParseIndexCode_Invalid(t *testing.T) {
	// here we only test the cases that we "determine should fail":
	// - 99: outIdx == inIdx
	// - 123: not two digits
	cases := []int{99, 123}

	for _, code := range cases {
		_, _, err := parseIndexCode(code)
		if err == nil {
			t.Fatalf("parseIndexCode(%d) expected error, got nil", code)
		}
	}
}

func TestFindPairByIdx(t *testing.T) {
	pairs := []CurvePair{
		{InIndex: 0, OutIndex: 1},
		{InIndex: 1, OutIndex: 2},
		{InIndex: 2, OutIndex: 0},
	}

	// found
	p, ok := findPairByIdx(pairs, 1, 2)
	if !ok {
		t.Fatalf("expected to find pair for (soldID=1,boughtID=2)")
	}
	if p.InIndex != 1 || p.OutIndex != 2 {
		t.Fatalf("unexpected pair: InIndex=%d OutIndex=%d, want (1,2)", p.InIndex, p.OutIndex)
	}

	// not found
	_, ok = findPairByIdx(pairs, 2, 2)
	if ok {
		t.Fatalf("expected not to find pair for (soldID=2,boughtID=2)")
	}
}

func TestGetSwapDataCurve_Valid(t *testing.T) {
	swap := CurveSwap{
		Amount0: 100,
		Amount1: 25,
	}

	price, volume := getSwapDataCurve(swap)
	if volume != 25 {
		t.Fatalf("volume = %f, want 25", volume)
	}
	if price != 4 {
		t.Fatalf("price = %f, want 4 (100/25)", price)
	}
}

func TestGetSwapDataCurve_InvalidVolume(t *testing.T) {
	// volume == 0 -> price should be NaN to signal invalid
	swap := CurveSwap{
		Amount0: 100,
		Amount1: 0,
	}
	price, volume := getSwapDataCurve(swap)
	if volume != 0 {
		t.Fatalf("volume = %f, want 0", volume)
	}
	if !math.IsNaN(price) {
		t.Fatalf("price = %f, want NaN when volume==0", price)
	}
}

func TestMakeCurveTrade(t *testing.T) {
	pair := CurvePair{
		OutAsset: models.Asset{
			Symbol:   "USDC",
			Decimals: 6,
		},
		InAsset: models.Asset{
			Symbol:   "USDT",
			Decimals: 6,
		},
		Address: common.HexToAddress("0x0000000000000000000000000000000000000001"),
	}

	price := 1.001
	volume := 123.45
	now := time.Now()
	addr := pair.Address
	txID := "0x1234"
	exName := "Curve"
	chain := "Ethereum"

	trade := makeCurveTrade(pair, price, volume, now, addr, txID, exName, chain)

	if trade.Price != price {
		t.Fatalf("trade.Price = %f, want %f", trade.Price, price)
	}
	if trade.Volume != volume {
		t.Fatalf("trade.Volume = %f, want %f", trade.Volume, volume)
	}
	if trade.BaseToken.Symbol != "USDT" || trade.QuoteToken.Symbol != "USDC" {
		t.Fatalf("unexpected base/quote: base=%s quote=%s",
			trade.BaseToken.Symbol, trade.QuoteToken.Symbol)
	}
	if trade.PoolAddress != addr.Hex() {
		t.Fatalf("trade.PoolAddress = %s, want %s", trade.PoolAddress, addr.Hex())
	}
	if trade.ForeignTradeID != txID {
		t.Fatalf("trade.ForeignTradeID = %s, want %s", trade.ForeignTradeID, txID)
	}
	if trade.Exchange.Name != exName || trade.Exchange.Blockchain != chain {
		t.Fatalf("unexpected exchange: %+v", trade.Exchange)
	}
}

func TestIsNative(t *testing.T) {
	native := common.HexToAddress(NativeETHSentinel)
	if !isNative(native) {
		t.Fatalf("isNative(%s) = false, want true", native.Hex())
	}

	nonNative := common.HexToAddress("0x0000000000000000000000000000000000000001")
	if isNative(nonNative) {
		t.Fatalf("isNative(%s) = true, want false", nonNative.Hex())
	}
}

func TestNativeAsset(t *testing.T) {
	chain := "Ethereum"
	a := nativeAsset(chain)

	if a.Symbol != "ETH" {
		t.Fatalf("nativeAsset.Symbol = %s, want ETH", a.Symbol)
	}
	if a.Decimals != 18 {
		t.Fatalf("nativeAsset.Decimals = %d, want 18", a.Decimals)
	}
	if a.Blockchain != chain {
		t.Fatalf("nativeAsset.Blockchain = %s, want %s", a.Blockchain, chain)
	}
	if !common.IsHexAddress(a.Address) {
		t.Fatalf("nativeAsset.Address = %s is not a hex address", a.Address)
	}
	if common.HexToAddress(a.Address) != common.HexToAddress(NativeETHSentinel) {
		t.Fatalf("nativeAsset.Address = %s, want %s", a.Address, NativeETHSentinel)
	}
}

func TestExtractSwapData_CurvepoolTokenExchange(t *testing.T) {
	s := &CurveScraper{}

	addr := common.HexToAddress("0x0000000000000000000000000000000000000002")
	txHash := common.HexToHash("0x00000000000000000000000000000000000000000000000000000000000000aa")

	ev := curvepool.CurvepoolTokenExchange{
		Raw: types.Log{
			Address: addr,
			TxHash:  txHash,
		},
		SoldId:       big.NewInt(1),
		BoughtId:     big.NewInt(2),
		TokensSold:   big.NewInt(1000),
		TokensBought: big.NewInt(2000),
	}

	data, err := s.extractSwapData(ev)
	if err != nil {
		t.Fatalf("extractSwapData curvepool: unexpected error: %v", err)
	}
	if data.addr != addr {
		t.Fatalf("addr = %s, want %s", data.addr.Hex(), addr.Hex())
	}
	if data.soldID != 1 || data.boughtID != 2 {
		t.Fatalf("soldID/boughtID = (%d,%d), want (1,2)", data.soldID, data.boughtID)
	}
	if data.sold.Cmp(big.NewInt(1000)) != 0 || data.bought.Cmp(big.NewInt(2000)) != 0 {
		t.Fatalf("sold/bought = (%s,%s), want (1000,2000)", data.sold, data.bought)
	}
	if data.swapID != txHash.Hex() {
		t.Fatalf("swapID = %s, want %s", data.swapID, txHash.Hex())
	}
}

func TestExtractSwapData_CurvefifactoryTokenExchange(t *testing.T) {
	s := &CurveScraper{}

	addr := common.HexToAddress("0x0000000000000000000000000000000000000003")
	txHash := common.HexToHash("0xbb000000000000000000000000000000000000000000000000000000000000bb")

	ev := curvefifactory.CurvefifactoryTokenExchange{
		Raw: types.Log{
			Address: addr,
			TxHash:  txHash,
		},
		SoldId:       big.NewInt(0),
		BoughtId:     big.NewInt(1),
		TokensSold:   big.NewInt(111),
		TokensBought: big.NewInt(222),
	}

	data, err := s.extractSwapData(ev)
	if err != nil {
		t.Fatalf("extractSwapData curvefifactory: unexpected error: %v", err)
	}
	if data.addr != addr {
		t.Fatalf("addr = %s, want %s", data.addr.Hex(), addr.Hex())
	}
	if data.soldID != 0 || data.boughtID != 1 {
		t.Fatalf("soldID/boughtID = (%d,%d), want (0,1)", data.soldID, data.boughtID)
	}
	if data.sold.Cmp(big.NewInt(111)) != 0 || data.bought.Cmp(big.NewInt(222)) != 0 {
		t.Fatalf("sold/bought = (%s,%s), want (111,222)", data.sold, data.bought)
	}
	if data.swapID != txHash.Hex() {
		t.Fatalf("swapID = %s, want %s", data.swapID, txHash.Hex())
	}
}

func TestExtractSwapData_TwoCryptoTokenExchange(t *testing.T) {
	s := &CurveScraper{}

	addr := common.HexToAddress("0x0000000000000000000000000000000000000004")
	txHash := common.HexToHash("0xcc000000000000000000000000000000000000000000000000000000000000cc")

	ev := curvefitwocryptooptimized.CurvefitwocryptooptimizedTokenExchange{
		Raw: types.Log{
			Address: addr,
			TxHash:  txHash,
		},
		SoldId:       big.NewInt(2),
		BoughtId:     big.NewInt(0),
		TokensSold:   big.NewInt(3333),
		TokensBought: big.NewInt(4444),
	}

	data, err := s.extractSwapData(ev)
	if err != nil {
		t.Fatalf("extractSwapData twocrypto: unexpected error: %v", err)
	}
	if data.addr != addr {
		t.Fatalf("addr = %s, want %s", data.addr.Hex(), addr.Hex())
	}
	if data.soldID != 2 || data.boughtID != 0 {
		t.Fatalf("soldID/boughtID = (%d,%d), want (2,0)", data.soldID, data.boughtID)
	}
	if data.sold.Cmp(big.NewInt(3333)) != 0 || data.bought.Cmp(big.NewInt(4444)) != 0 {
		t.Fatalf("sold/bought = (%s,%s), want (3333,4444)", data.sold, data.bought)
	}
	if data.swapID != txHash.Hex() {
		t.Fatalf("swapID = %s, want %s", data.swapID, txHash.Hex())
	}
}

func TestExtractSwapData_CurvepoolTokenExchangeUnderlying(t *testing.T) {
	s := &CurveScraper{}

	addr := common.HexToAddress("0x0000000000000000000000000000000000000005")
	txHash := common.HexToHash("0xdd000000000000000000000000000000000000000000000000000000000000dd")

	ev := curvepool.CurvepoolTokenExchangeUnderlying{
		Raw: types.Log{
			Address: addr,
			TxHash:  txHash,
		},
		SoldId:       big.NewInt(1),
		BoughtId:     big.NewInt(0),
		TokensSold:   big.NewInt(555),
		TokensBought: big.NewInt(666),
	}

	data, err := s.extractSwapData(ev)
	if err != nil {
		t.Fatalf("extractSwapData underlying: unexpected error: %v", err)
	}
	if data.addr != addr {
		t.Fatalf("addr = %s, want %s", data.addr.Hex(), addr.Hex())
	}
	if data.soldID != 1 || data.boughtID != 0 {
		t.Fatalf("soldID/boughtID = (%d,%d), want (1,0)", data.soldID, data.boughtID)
	}
	if data.sold.Cmp(big.NewInt(555)) != 0 || data.bought.Cmp(big.NewInt(666)) != 0 {
		t.Fatalf("sold/bought = (%s,%s), want (555,666)", data.sold, data.bought)
	}
	if data.swapID != txHash.Hex() {
		t.Fatalf("swapID = %s, want %s", data.swapID, txHash.Hex())
	}
}

func TestExtractSwapData_UnknownType(t *testing.T) {
	s := &CurveScraper{}

	_, err := s.extractSwapData(struct{}{})
	if err == nil {
		t.Fatalf("extractSwapData(struct{}) expected error, got nil")
	}
}

func TestCurveProbeAmount(t *testing.T) {
	minRaw := big.NewInt(10_000)
	testCases := []struct {
		name     string
		sold     *big.Int
		bought   *big.Int
		expected *big.Int
	}{
		// 1000 USDT -> USDC: 1/1000 of the swap.
		{"large swap", big.NewInt(1000e6), big.NewInt(999e6), big.NewInt(1e6)},
		// bought side limits the divisor to bought/minRaw = 5.
		{"small bought side", pow10Int(20), big.NewInt(50_000), new(big.Int).Quo(pow10Int(20), big.NewInt(5))},
		// both sides at the threshold: probe equals the swap.
		{"at threshold", big.NewInt(10_000), big.NewInt(10_000), big.NewInt(10_000)},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := curveProbeAmount(tc.sold, tc.bought, minRaw); got.Cmp(tc.expected) != 0 {
				t.Errorf("got %v, want %v", got, tc.expected)
			}
		})
	}
	// minRaw of zero must not divide by zero.
	if got := curveProbeAmount(big.NewInt(1000), big.NewInt(1000), big.NewInt(0)); got.Cmp(big.NewInt(1)) != 0 {
		t.Errorf("minRaw=0: got %v, want 1", got)
	}
}

func TestCurveSpotDeviation(t *testing.T) {
	testCases := []struct {
		name                string
		sold, bought        *big.Int
		dx, dy              *big.Int
		expected, tolerance float64
	}{
		{"exec equals spot", big.NewInt(1000e6), big.NewInt(999e6), big.NewInt(1e6), big.NewInt(999_000), 0, 1e-12},
		{"exec 10% worse", big.NewInt(1000e6), big.NewInt(900e6), big.NewInt(1e6), big.NewInt(1e6), 1.0/0.9 - 1, 1e-12},
		{"different decimals cancel", pow10Int(18), big.NewInt(3000e6), pow10Int(15), big.NewInt(3e6), 0, 1e-12},
		{"zero dy", big.NewInt(1000), big.NewInt(1000), big.NewInt(1), big.NewInt(0), math.Inf(1), 0},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := curveSpotDeviation(tc.sold, tc.bought, tc.dx, tc.dy)
			if math.IsInf(tc.expected, 1) {
				if !math.IsInf(got, 1) {
					t.Errorf("got %v, want +Inf", got)
				}
				return
			}
			if math.Abs(got-tc.expected) > tc.tolerance {
				t.Errorf("got %v, want %v", got, tc.expected)
			}
		})
	}
}

func TestHandleRawSwapSanityChecks(t *testing.T) {
	addr := common.HexToAddress("0x0000000000000000000000000000000000000c01")
	// USDT (index 0) sold for USDC (index 1), both 6 decimals.
	pair := CurvePair{
		InAsset:  models.Asset{Symbol: "USDT", Decimals: 6},
		OutAsset: models.Asset{Symbol: "USDC", Decimals: 6},
		InIndex:  0,
		OutIndex: 1,
		Address:  addr,
	}
	base := &BaseDEXScraper{
		exchange:         models.Exchange{Name: CURVE_EXCHANGE, Blockchain: "Ethereum"},
		lastTradeTimeMap: make(map[common.Address]time.Time),
	}
	lock := &sync.RWMutex{}

	// Spot: 1 USDT -> 0.9996 USDC, at the block before the swap.
	spot := func(ctx context.Context, kind curveSwapKind, pool common.Address, i, j int, dx *big.Int, block uint64) (*big.Int, error) {
		if block != 100 || i != 0 || j != 1 || pool != addr {
			return nil, errors.New("unexpected probe arguments")
		}
		dy := new(big.Int).Mul(dx, big.NewInt(9996))
		return dy.Quo(dy, big.NewInt(10_000)), nil
	}
	failing := func(context.Context, curveSwapKind, common.Address, int, int, *big.Int, uint64) (*big.Int, error) {
		return nil, errors.New("rpc down")
	}

	exchange := func(sold, bought int64) curvepool.CurvepoolTokenExchange {
		return curvepool.CurvepoolTokenExchange{
			SoldId: big.NewInt(0), BoughtId: big.NewInt(1),
			TokensSold: big.NewInt(sold), TokensBought: big.NewInt(bought),
			Raw: types.Log{Address: addr, BlockNumber: 100},
		}
	}
	removed := exchange(1000e6, 999e6)
	removed.Raw.Removed = true
	underlying := curvepool.CurvepoolTokenExchangeUnderlying{
		SoldId: big.NewInt(0), BoughtId: big.NewInt(1),
		TokensSold: big.NewInt(1000e6), TokensBought: big.NewInt(999e6),
		Raw: types.Log{Address: addr, BlockNumber: 100},
	}
	matchingPair := pair
	matchingPair.Underlying = underlyingMatch
	mismatchingPair := pair
	mismatchingPair.Underlying = underlyingMismatch

	resolvesMatch := func(context.Context, common.Address, int, common.Address) (bool, error) { return true, nil }
	resolvesErr := func(context.Context, common.Address, int, common.Address) (bool, error) {
		return false, errors.New("connection reset")
	}

	testCases := []struct {
		name           string
		pair           CurvePair
		getDy          curveGetDyFunc
		underlying     curveUnderlyingFunc
		ev             interface{}
		wantTrade      bool
		wantUnderlying curveUnderlyingState
	}{
		{"regular swap", pair, spot, nil, exchange(1000e6, 999e6), true, underlyingUnknown},
		{"high impact swap", pair, spot, nil, exchange(1000e6, 900e6), false, underlyingUnknown},
		{"probe fails open", pair, failing, nil, exchange(1000e6, 900e6), true, underlyingUnknown},
		{"dust swap", pair, spot, nil, exchange(1000, 999), false, underlyingUnknown},
		{"reorged log", pair, spot, nil, removed, false, underlyingUnknown},
		{"underlying, coins differ", mismatchingPair, spot, nil, underlying, false, underlyingMismatch},
		{"underlying, coins match", matchingPair, spot, nil, underlying, true, underlyingMatch},
		{"underlying, undecided then resolved", pair, spot, resolvesMatch, underlying, true, underlyingMatch},
		{"underlying, undecided stays undecided", pair, spot, resolvesErr, underlying, false, underlyingUnknown},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s := &CurveScraper{
				poolMap:    map[common.Address][]CurvePair{addr: {tc.pair}},
				exchange:   CURVE_EXCHANGE,
				blockchain: "Ethereum",
				getDy:      tc.getDy,
				underlying: tc.underlying,
			}
			delete(base.lastTradeTimeMap, addr)
			tradesChan := make(chan models.Trade, 1)
			s.handleRawSwap(context.Background(), tc.ev, base, addr, lock, tradesChan)
			select {
			case trade := <-tradesChan:
				if !tc.wantTrade {
					t.Errorf("unexpected trade with price %v", trade.Price)
				}
			default:
				if tc.wantTrade {
					t.Errorf("expected a trade, got none")
				}
			}
			// Every event, including dropped ones, refreshes the watchdog's liveness timestamp.
			if _, ok := base.lastTradeTimeMap[addr]; !ok {
				t.Errorf("liveness timestamp not updated")
			}
			if got := s.poolMap[addr][0].Underlying; got != tc.wantUnderlying {
				t.Errorf("underlying state = %v, want %v", got, tc.wantUnderlying)
			}
		})
	}
}

func TestCurveSpotProbeCacheAndFailures(t *testing.T) {
	addr := common.HexToAddress("0x0000000000000000000000000000000000000c02")
	base := &BaseDEXScraper{lastTradeTimeMap: make(map[common.Address]time.Time)}
	minRaw := big.NewInt(10_000)

	calls := 0
	fail := false
	s := &CurveScraper{
		getDy: func(_ context.Context, _ curveSwapKind, _ common.Address, _, _ int, dx *big.Int, _ uint64) (*big.Int, error) {
			calls++
			if fail {
				return nil, errors.New("rpc down")
			}
			return new(big.Int).Set(dx), nil
		},
	}
	swap := func(block uint64, sold int64) rawSwapData {
		return rawSwapData{addr: addr, soldID: 0, boughtID: 1, sold: big.NewInt(sold), bought: big.NewInt(sold), blockNumber: block}
	}
	key := curveProbeKey{pool: addr, kind: curveKindPool, i: 0, j: 1}

	// Two swaps in the same block share one probe, even with different sizes.
	if _, _, err := s.spotProbe(context.Background(), base, swap(100, 1e9), minRaw); err != nil {
		t.Fatal(err)
	}
	dx, _, err := s.spotProbe(context.Background(), base, swap(100, 5e8), minRaw)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("same block: got %d calls, want 1", calls)
	}
	if dx.Cmp(big.NewInt(1e6)) != 0 {
		t.Fatalf("cached dx = %v, want the first probe's 1e6", dx)
	}
	// A new block needs a new probe.
	if _, _, err := s.spotProbe(context.Background(), base, swap(101, 1e9), minRaw); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("new block: got %d calls, want 2", calls)
	}

	// A failure is cached for its block and starts a backoff: no further calls until it expires.
	clock := time.Unix(1_000_000, 0)
	s.now = func() time.Time { return clock }
	fail = true
	calls = 0
	if _, _, err := s.spotProbe(context.Background(), base, swap(102, 1e9), minRaw); err == nil || errors.Is(err, errCurveProbeSkipped) {
		t.Fatalf("first failure: got %v, want the RPC error", err)
	}
	if _, _, err := s.spotProbe(context.Background(), base, swap(102, 5e8), minRaw); !errors.Is(err, errCurveProbeSkipped) {
		t.Fatalf("same block after failure: got %v, want errCurveProbeSkipped", err)
	}
	if _, _, err := s.spotProbe(context.Background(), base, swap(103, 1e9), minRaw); !errors.Is(err, errCurveProbeSkipped) {
		t.Fatalf("during cooldown: got %v, want errCurveProbeSkipped", err)
	}
	if calls != 1 {
		t.Fatalf("calls during outage = %d, want 1", calls)
	}

	// After the cooldown, the next probe is attempted; another failure doubles the cooldown.
	clock = clock.Add(curveRetryCooldownMin)
	if _, _, err := s.spotProbe(context.Background(), base, swap(104, 1e9), minRaw); err == nil || errors.Is(err, errCurveProbeSkipped) {
		t.Fatalf("after cooldown: got %v, want the RPC error", err)
	}
	if calls != 2 {
		t.Fatalf("calls after cooldown = %d, want 2", calls)
	}
	if got, want := s.probeRetryAt[key], clock.Add(2*curveRetryCooldownMin); !got.Equal(want) {
		t.Fatalf("retry at %v, want %v", got, want)
	}
	if got := s.probeFailures[key]; got != 2 {
		t.Fatalf("failures = %d, want 2", got)
	}

	// A successful probe after the cooldown resets failures and backoff.
	clock = clock.Add(2 * curveRetryCooldownMin)
	fail = false
	if _, _, err := s.spotProbe(context.Background(), base, swap(200, 1e9), minRaw); err != nil {
		t.Fatal(err)
	}
	if got := s.probeFailures[key]; got != 0 {
		t.Fatalf("failures after success = %d, want 0", got)
	}
	if _, ok := s.probeRetryAt[key]; ok {
		t.Fatal("backoff not cleared after success")
	}
}

func TestCurveRetryCooldown(t *testing.T) {
	testCases := []struct {
		failures int
		expected time.Duration
	}{
		{1, curveRetryCooldownMin},
		{2, 2 * curveRetryCooldownMin},
		{3, 4 * curveRetryCooldownMin},
		{10, curveRetryCooldownMax},
		{1000, curveRetryCooldownMax},
	}
	for _, tc := range testCases {
		if got := curveRetryCooldown(tc.failures); got != tc.expected {
			t.Errorf("curveRetryCooldown(%d) = %v, want %v", tc.failures, got, tc.expected)
		}
	}
}

func TestIsDefiniteCallFailure(t *testing.T) {
	testCases := []struct {
		name     string
		err      error
		expected bool
	}{
		{"revert", errors.New("execution reverted"), true},
		{"no code", bind.ErrNoCode, true},
		{"empty return data", errors.New("abi: attempting to unmarshall an empty string while arguments are expected"), true},
		{"timeout", context.DeadlineExceeded, false},
		{"connection", errors.New("dial tcp: connection refused"), false},
		{"rate limit", errors.New("429 Too Many Requests"), false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDefiniteCallFailure(tc.err); got != tc.expected {
				t.Errorf("got %v, want %v", got, tc.expected)
			}
		})
	}
}

func TestSetUnderlyingStateCopyOnWrite(t *testing.T) {
	addr := common.HexToAddress("0x0000000000000000000000000000000000000c03")
	lock := &sync.RWMutex{}
	s := &CurveScraper{poolMap: map[common.Address][]CurvePair{addr: {
		{Address: addr, InIndex: 0, OutIndex: 1},
		{Address: addr, InIndex: 1, OutIndex: 0},
	}}}

	lock.RLock()
	snapshot := s.poolMap[addr]
	lock.RUnlock()

	// Concurrent readers iterate their snapshot after releasing the lock.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				for _, p := range snapshot {
					_ = p.Underlying
				}
			}
		}()
	}
	s.setUnderlyingState(addr, 1, 0, underlyingMatch, lock)
	wg.Wait()

	if snapshot[0].Underlying != underlyingUnknown {
		t.Errorf("snapshot was modified in place: %v", snapshot[0].Underlying)
	}
	got := s.poolMap[addr]
	if got[0].Underlying != underlyingMatch || got[1].Underlying != underlyingUnknown {
		t.Errorf("published states = %v, %v, want match, unknown", got[0].Underlying, got[1].Underlying)
	}
}

func TestResolveUnderlyingTimeoutAndBackoff(t *testing.T) {
	pool := common.HexToAddress("0x0000000000000000000000000000000000000c04")
	other := common.HexToAddress("0x0000000000000000000000000000000000000c05")
	coin0 := common.HexToAddress("0x00000000000000000000000000000000000000a0")
	coin1 := common.HexToAddress("0x00000000000000000000000000000000000000a1")

	clock := time.Unix(1_000_000, 0)
	calls := 0
	fail := true
	s := &CurveScraper{
		now: func() time.Time { return clock },
		underlying: func(ctx context.Context, _ common.Address, _ int, _ common.Address) (bool, error) {
			calls++
			// The check blocks the pool's event loop, so it must always be bounded.
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > curveCallTimeout {
				t.Errorf("underlying check without deadline of at most %v", curveCallTimeout)
			}
			if fail {
				return false, errors.New("connection reset")
			}
			return true, nil
		},
	}
	resolve := func(p common.Address) curveUnderlyingState {
		return s.resolveUnderlying(context.Background(), nil, p, 1, 0, coin1, coin0)
	}

	// A transport error leaves the pair undecided and starts a backoff.
	if got := resolve(pool); got != underlyingUnknown {
		t.Fatalf("first failure: got %v, want unknown", got)
	}
	if got := resolve(pool); got != underlyingUnknown || calls != 1 {
		t.Fatalf("during cooldown: got %v with %d calls, want unknown with 1 call", got, calls)
	}

	// The backoff is per pair: another pool is still checked.
	fail = false
	if got := resolve(other); got != underlyingMatch || calls != 3 {
		t.Fatalf("other pool: got %v with %d calls, want match with 3 calls", got, calls)
	}

	// After the cooldown it is retried; another failure doubles the cooldown.
	fail = true
	clock = clock.Add(curveRetryCooldownMin)
	if got := resolve(pool); got != underlyingUnknown || calls != 4 {
		t.Fatalf("after cooldown: got %v with %d calls, want unknown with 4 calls", got, calls)
	}
	key := curveUnderlyingKey{pool: pool, outIdx: 1, inIdx: 0}
	if got, want := s.underlyingRetryAt[key], clock.Add(2*curveRetryCooldownMin); !got.Equal(want) {
		t.Fatalf("retry at %v, want %v", got, want)
	}

	// A decided result clears failures and backoff.
	fail = false
	clock = clock.Add(2 * curveRetryCooldownMin)
	if got := resolve(pool); got != underlyingMatch {
		t.Fatalf("after recovery: got %v, want match", got)
	}
	if _, ok := s.underlyingRetryAt[key]; ok || s.underlyingFailures[key] != 0 {
		t.Fatal("failures/backoff not cleared after a decided result")
	}
}

func TestCurveSpotProbeFailuresPerDirection(t *testing.T) {
	addr := common.HexToAddress("0x0000000000000000000000000000000000000c06")
	base := &BaseDEXScraper{lastTradeTimeMap: make(map[common.Address]time.Time)}
	minRaw := big.NewInt(10_000)

	clock := time.Unix(1_000_000, 0)
	calls := map[curveSwapKind]int{}
	// get_dy works, get_dy_underlying always reverts.
	s := &CurveScraper{
		now: func() time.Time { return clock },
		getDy: func(_ context.Context, kind curveSwapKind, _ common.Address, _, _ int, dx *big.Int, _ uint64) (*big.Int, error) {
			calls[kind]++
			if kind == curveKindUnderlying {
				return nil, errors.New("execution reverted")
			}
			return new(big.Int).Set(dx), nil
		},
	}
	swap := func(kind curveSwapKind, block uint64) rawSwapData {
		return rawSwapData{addr: addr, soldID: 0, boughtID: 1, sold: big.NewInt(1e9), bought: big.NewInt(1e9), kind: kind, blockNumber: block}
	}
	underlyingKey := curveProbeKey{pool: addr, kind: curveKindUnderlying, i: 0, j: 1}

	for block := uint64(100); block < 100+curveProbeWarnAfter; block++ {
		// Each underlying failure must not put the regular direction into a cooldown ...
		if _, _, err := s.spotProbe(context.Background(), base, swap(curveKindUnderlying, block), minRaw); err == nil {
			t.Fatalf("block %d: underlying probe succeeded, want error", block)
		}
		if _, _, err := s.spotProbe(context.Background(), base, swap(curveKindPool, block), minRaw); err != nil {
			t.Fatalf("block %d: regular probe skipped after underlying failure: %v", block, err)
		}
		// ... and the regular successes must not reset the underlying failure streak.
		if got, want := s.probeFailures[underlyingKey], int(block-99); got != want {
			t.Fatalf("block %d: underlying failures = %d, want %d", block, got, want)
		}
		clock = clock.Add(curveRetryCooldown(s.probeFailures[underlyingKey]))
	}
	if calls[curveKindPool] != curveProbeWarnAfter || calls[curveKindUnderlying] != curveProbeWarnAfter {
		t.Fatalf("calls = %v, want %d per kind", calls, curveProbeWarnAfter)
	}
	// The underlying backoff kept growing: the loop advanced the clock by exactly the cooldown
	// after the last failure, which ends where the retry time points.
	if got := s.probeRetryAt[underlyingKey]; !got.Equal(clock) {
		t.Fatalf("underlying retry at %v, want %v", got, clock)
	}
	if got := curveRetryCooldown(curveProbeWarnAfter); got != 4*curveRetryCooldownMin {
		t.Fatalf("cooldown after %d failures = %v, want %v", curveProbeWarnAfter, got, 4*curveRetryCooldownMin)
	}
}
