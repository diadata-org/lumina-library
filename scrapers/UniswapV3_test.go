package scrapers

import (
	"math"
	"math/big"
	"sync"
	"testing"
	"time"

	PancakeswapV3Pair "github.com/diadata-org/lumina-library/contracts/pancakeswapv3"
	UniswapV3Pair "github.com/diadata-org/lumina-library/contracts/uniswapv3/uniswapV3Pair"
	"github.com/diadata-org/lumina-library/models"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// helper: construct 10^n
func pow10Int(n int64) *big.Int {
	base := big.NewInt(10)
	exp := big.NewInt(n)
	return new(big.Int).Exp(base, exp, nil)
}

// helper: float comparison
func almostEqualUniV3(a, b, eps float64) bool {
	return math.Abs(a-b) <= eps
}

// ---------------------------------------------------------
// 1) normalizeUniV3Swap - UniswapV3PairSwap
// ---------------------------------------------------------

func TestNormalizeUniV3Swap_UniswapV3(t *testing.T) {
	addr := common.HexToAddress("0x0000000000000000000000000000000000000123")

	// Token0: 18 decimals, Token1: 6 decimals
	token0 := models.Asset{Symbol: "T0", Decimals: 18}
	token1 := models.Asset{Symbol: "T1", Decimals: 6}

	// Divisor0 = 10^18, Divisor1 = 10^6
	div0 := new(big.Float).SetInt(pow10Int(18))
	div1 := new(big.Float).SetInt(pow10Int(6))

	pair := UniV3Pair{
		Token0:   token0,
		Token1:   token1,
		Address:  addr,
		Order:    0,
		Divisor0: div0,
		Divisor1: div1,
	}

	s := &UniswapV3Scraper{
		poolMap: map[common.Address]UniV3Pair{
			addr: pair,
		},
	}

	// Amount0 = 2 * 10^18 -> 2.0
	// Amount1 = 5 * 10^6  -> 5.0
	amt0 := new(big.Int).Mul(big.NewInt(2), pow10Int(18))
	amt1 := new(big.Int).Mul(big.NewInt(5), pow10Int(6))

	swap := UniswapV3Pair.UniswapV3PairSwap{
		Amount0: amt0,
		Amount1: amt1,
		Raw: types.Log{
			Address: addr,
			TxHash:  common.HexToHash("0xabc"),
		},
	}

	normalized := s.normalizeUniV3Swap(&swap)

	if normalized.ID != swap.Raw.TxHash.Hex() {
		t.Fatalf("expected ID %s, got %s", swap.Raw.TxHash.Hex(), normalized.ID)
	}
	if normalized.Pair.Address != addr {
		t.Fatalf("expected pair address %s, got %s", addr.Hex(), normalized.Pair.Address.Hex())
	}

	if !almostEqualUniV3(normalized.Amount0, 2.0, 1e-9) {
		t.Fatalf("expected Amount0 ~ 2.0, got %f", normalized.Amount0)
	}
	if !almostEqualUniV3(normalized.Amount1, 5.0, 1e-9) {
		t.Fatalf("expected Amount1 ~ 5.0, got %f", normalized.Amount1)
	}
}

// ---------------------------------------------------------
// 2) normalizeUniV3Swap - Pancakev3pairSwap
// ---------------------------------------------------------

func TestNormalizeUniV3Swap_PancakeswapV3(t *testing.T) {
	addr := common.HexToAddress("0x0000000000000000000000000000000000000456")

	token0 := models.Asset{Symbol: "P0", Decimals: 18}
	token1 := models.Asset{Symbol: "P1", Decimals: 6}

	div0 := new(big.Float).SetInt(pow10Int(18))
	div1 := new(big.Float).SetInt(pow10Int(6))

	pair := UniV3Pair{
		Token0:   token0,
		Token1:   token1,
		Address:  addr,
		Order:    0,
		Divisor0: div0,
		Divisor1: div1,
	}

	s := &UniswapV3Scraper{
		poolMap: map[common.Address]UniV3Pair{
			addr: pair,
		},
	}

	// Amount0 = 3 * 10^18 -> 3.0
	// Amount1 = 7 * 10^6  -> 7.0
	amt0 := new(big.Int).Mul(big.NewInt(3), pow10Int(18))
	amt1 := new(big.Int).Mul(big.NewInt(7), pow10Int(6))

	swap := PancakeswapV3Pair.Pancakev3pairSwap{
		Amount0: amt0,
		Amount1: amt1,
		Raw: types.Log{
			Address: addr,
			TxHash:  common.HexToHash("0xdef"),
		},
	}

	normalized := s.normalizeUniV3Swap(&swap)

	if normalized.ID != swap.Raw.TxHash.Hex() {
		t.Fatalf("expected ID %s, got %s", swap.Raw.TxHash.Hex(), normalized.ID)
	}
	if normalized.Pair.Address != addr {
		t.Fatalf("expected pair address %s, got %s", addr.Hex(), normalized.Pair.Address.Hex())
	}

	if !almostEqualUniV3(normalized.Amount0, 3.0, 1e-9) {
		t.Fatalf("expected Amount0 ~ 3.0, got %f", normalized.Amount0)
	}
	if !almostEqualUniV3(normalized.Amount1, 7.0, 1e-9) {
		t.Fatalf("expected Amount1 ~ 7.0, got %f", normalized.Amount1)
	}
}

// ---------------------------------------------------------
// 3) getSwapDataUniV3
// ---------------------------------------------------------

func TestGetSwapDataUniV3_NormalCase(t *testing.T) {
	swap := UniswapV3Swap{
		ID:      "tx1",
		Amount0: 2.0,
		Amount1: 10.0,
	}

	price, volume := getSwapDataUniV3(swap)

	if volume != 2.0 {
		t.Fatalf("expected volume 2.0, got %f", volume)
	}
	if price != 5.0 {
		t.Fatalf("expected price 5.0 (=10/2), got %f", price)
	}
}

func TestGetSwapDataUniV3_ZeroAmount0(t *testing.T) {
	swap := UniswapV3Swap{
		ID:      "tx_zero",
		Amount0: 0.0,
		Amount1: 10.0,
	}

	price, volume := getSwapDataUniV3(swap)

	if price != 0 || volume != 0 {
		t.Fatalf("expected (0,0) when Amount0=0, got (price=%f, volume=%f)", price, volume)
	}
}

// ---------------------------------------------------------
// 4) makeTrade
// ---------------------------------------------------------

func TestMakeTrade(t *testing.T) {
	addr := common.HexToAddress("0x0000000000000000000000000000000000000abc")
	token0 := models.Asset{Symbol: "QUOTE", Decimals: 18}
	token1 := models.Asset{Symbol: "BASE", Decimals: 18}

	pair := UniV3Pair{
		Token0:  token0,
		Token1:  token1,
		Address: addr,
		Order:   0,
	}

	now := time.Now().Truncate(time.Second)
	price := 123.45
	volume := 6.78
	txID := "0xtxid"

	tr := makeTrade(
		pair,
		price,
		volume,
		now,
		addr,
		txID,
		"UniswapV3",
		"ethereum",
	)

	if tr.Price != price {
		t.Fatalf("expected price %f, got %f", price, tr.Price)
	}
	if tr.Volume != volume {
		t.Fatalf("expected volume %f, got %f", volume, tr.Volume)
	}
	if tr.BaseToken.Symbol != "BASE" || tr.QuoteToken.Symbol != "QUOTE" {
		t.Fatalf("unexpected tokens: base=%s, quote=%s", tr.BaseToken.Symbol, tr.QuoteToken.Symbol)
	}
	if tr.PoolAddress != addr.Hex() {
		t.Fatalf("expected pool address %s, got %s", addr.Hex(), tr.PoolAddress)
	}
	if tr.ForeignTradeID != txID {
		t.Fatalf("expected ForeignTradeID %s, got %s", txID, tr.ForeignTradeID)
	}
	if tr.Exchange.Name != "UniswapV3" || tr.Exchange.Blockchain != "ethereum" {
		t.Fatalf("unexpected exchange: %+v", tr.Exchange)
	}
}

// ---------------------------------------------------------
// processOneSwap - sanity checks (rounding + price deviation)
// ---------------------------------------------------------

func TestProcessOneSwapSanityChecks(t *testing.T) {
	addr := common.HexToAddress("0x0000000000000000000000000000000000000456")
	// Token0: 18 decimals (e.g. WETH), Token1: 6 decimals (e.g. USDC), price ~3000.
	pair := UniV3Pair{
		Token0:   models.Asset{Symbol: "WETH", Decimals: 18},
		Token1:   models.Asset{Symbol: "USDC", Decimals: 6},
		Address:  addr,
		Order:    0,
		Divisor0: new(big.Float).SetInt(pow10Int(18)),
		Divisor1: new(big.Float).SetInt(pow10Int(6)),
		Fee:      0.003,
	}
	s := &UniswapV3Scraper{poolMap: map[common.Address]UniV3Pair{addr: pair}}
	base := &BaseDEXScraper{
		exchange:         models.Exchange{Name: UNISWAPV3_EXCHANGE, Blockchain: "Ethereum"},
		lastTradeTimeMap: make(map[common.Address]time.Time),
	}
	lock := &sync.RWMutex{}
	tradesChan := make(chan models.Trade, 10)

	removedSwap := func(sw *UniswapV3Pair.UniswapV3PairSwap) *UniswapV3Pair.UniswapV3PairSwap {
		sw.Raw.Removed = true
		return sw
	}
	mkSwap := func(amount0, amount1 *big.Int, postPrice float64) *UniswapV3Pair.UniswapV3PairSwap {
		return &UniswapV3Pair.UniswapV3PairSwap{
			Amount0:      amount0,
			Amount1:      amount1,
			SqrtPriceX96: sqrtPriceX96FromPrice(postPrice, 18, 6),
			Raw:          types.Log{Address: addr},
		}
	}

	testCases := []struct {
		name      string
		swap      *UniswapV3Pair.UniswapV3PairSwap
		wantTrade bool
	}{
		// No previous pool price: only the rounding check applies.
		{"first swap", mkSwap(pow10Int(18), big.NewInt(-2991e6), 3000), true},
		// Selling 1 WETH at ~3000*(1-fee) against pre-swap price 3000.
		{"regular swap", mkSwap(pow10Int(18), big.NewInt(-2991e6), 2999), true},
		// 3 raw units of USDC: price distorted by rounding. Price 2999 is still recorded.
		{"dust swap", mkSwap(pow10Int(9), big.NewInt(-3), 2999), false},
		// Execution at 2000 against pre-swap price 2999: dropped.
		{"high impact swap", mkSwap(pow10Int(18), big.NewInt(-2000e6), 1500), false},
		// Pre-swap price is now 1500 (post price of the dropped swap).
		{"swap after impact", mkSwap(pow10Int(18), big.NewInt(-1495e6), 1500), true},
		// Reorged log: skipped, and its price must not enter the tracker.
		{"reorged log", removedSwap(mkSwap(pow10Int(18), big.NewInt(-1495e6), 1000)), false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			before := s.prices.last[addr]
			delete(base.lastTradeTimeMap, addr)
			s.processOneSwap(base, pair, addr, tc.swap, tradesChan, lock)

			// Invariant: every non-reorged swap, dropped or not, becomes the next reference.
			wantTracked := tc.swap.SqrtPriceX96
			if tc.swap.Raw.Removed {
				wantTracked = before
			}
			if got := s.prices.last[addr]; got == nil || got.Cmp(wantTracked) != 0 {
				t.Errorf("tracked price = %v, want %v", got, wantTracked)
			}
			// Every event, including dropped ones, refreshes the watchdog's liveness timestamp.
			if _, ok := base.lastTradeTimeMap[addr]; !ok {
				t.Errorf("liveness timestamp not updated")
			}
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
		})
	}
}
