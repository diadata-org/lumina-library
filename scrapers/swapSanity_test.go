package scrapers

import (
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// sqrtPriceX96FromPrice computes sqrtPriceX96 for a scaled price (token0 in units of token1).
func sqrtPriceX96FromPrice(price float64, decimals0, decimals1 uint8) *big.Int {
	raw := new(big.Float).SetPrec(256).SetFloat64(price)
	exp := int64(decimals1) - int64(decimals0)
	scale := new(big.Float).SetPrec(256).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(absInt64(exp)), nil))
	if exp >= 0 {
		raw.Mul(raw, scale)
	} else {
		raw.Quo(raw, scale)
	}
	sp := new(big.Float).SetPrec(256).Sqrt(raw)
	sp.Mul(sp, q96)
	out, _ := sp.Int(nil)
	return out
}

func TestHasRoundingPrecision(t *testing.T) {
	minRaw := big.NewInt(10_000)
	testCases := []struct {
		name     string
		amount0  *big.Int
		amount1  *big.Int
		expected bool
	}{
		{"both large", big.NewInt(1_000_000), big.NewInt(-5_000_000), true},
		{"exactly at threshold", big.NewInt(10_000), big.NewInt(-10_000), true},
		{"amount0 small", big.NewInt(9_999), big.NewInt(-5_000_000), false},
		{"amount1 small negative", big.NewInt(5_000_000), big.NewInt(-42), false},
		{"zero", big.NewInt(0), big.NewInt(5_000_000), false},
		{"nil", nil, big.NewInt(5_000_000), false},
		{"18 decimals huge", new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil), big.NewInt(-1e12), true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasRoundingPrecision(tc.amount0, tc.amount1, minRaw); got != tc.expected {
				t.Errorf("got %v, want %v", got, tc.expected)
			}
		})
	}
}

func TestV2PriceAmounts(t *testing.T) {
	zero := big.NewInt(0)
	testCases := []struct {
		name                     string
		a0In, a0Out, a1In, a1Out *big.Int
		want0, want1             int64
	}{
		{"sell token0", big.NewInt(100), zero, zero, big.NewInt(200), 100, 200},
		{"sell token1", zero, big.NewInt(300), big.NewInt(400), zero, 300, 400},
		{"nil legs count as zero", big.NewInt(100), nil, nil, big.NewInt(200), 100, 200},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			a0, a1 := v2PriceAmounts(tc.a0In, tc.a0Out, tc.a1In, tc.a1Out)
			if a0 == nil || a1 == nil || a0.Int64() != tc.want0 || a1.Int64() != tc.want1 {
				t.Errorf("got (%v, %v), want (%d, %d)", a0, a1, tc.want0, tc.want1)
			}
		})
	}
}

// TestIsUnidirectionalV2 covers the flash swap shapes from the manipulation report: a flash
// swap that repays inside the callback can set three or four legs, and two of them alone give
// an arbitrary price. Such events must not count as trades.
func TestIsUnidirectionalV2(t *testing.T) {
	e18 := func(x float64) *big.Int {
		f := new(big.Float).Mul(big.NewFloat(x), big.NewFloat(1e18))
		i, _ := f.Int(nil)
		return i
	}
	zero := big.NewInt(0)
	testCases := []struct {
		name                     string
		a0In, a0Out, a1In, a1Out *big.Int
		expected                 bool
	}{
		{"sell token0", big.NewInt(100), zero, zero, big.NewInt(200), true},
		{"sell token1", zero, big.NewInt(300), big.NewInt(400), zero, true},
		{"nil legs count as zero", nil, big.NewInt(300), big.NewInt(400), nil, true},
		// Report case A: 2,500 TOK and 29.84 WETH in, 30 WETH out.
		{"flash A: token1 in and out", e18(2500), zero, e18(29.84), e18(30), false},
		// Report case B: 401,203.6 TOK in, 400,000 TOK and 1e12 wei out.
		{"flash B: token0 in and out", e18(401203.6), e18(400000), zero, big.NewInt(1e12), false},
		{"flash C: all four legs", e18(60600), e18(1000), e18(5), e18(30), false},
		{"same token in and out only", zero, zero, e18(30.09), e18(30), false},
		{"in only", e18(1), zero, zero, zero, false},
		{"out only", zero, e18(1), zero, zero, false},
		{"both in", e18(1), zero, e18(1), zero, false},
		{"all zero", zero, zero, zero, zero, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnidirectionalV2(tc.a0In, tc.a0Out, tc.a1In, tc.a1Out); got != tc.expected {
				t.Errorf("isUnidirectionalV2 = %v, want %v", got, tc.expected)
			}
			a0, a1 := v2PriceAmounts(tc.a0In, tc.a0Out, tc.a1In, tc.a1Out)
			if !tc.expected && (a0 != nil || a1 != nil) {
				t.Errorf("v2PriceAmounts = (%v, %v), want (nil, nil)", a0, a1)
			}
			// The rounding check must reject what v2PriceAmounts rejects.
			if !tc.expected && hasRoundingPrecision(a0, a1, big.NewInt(0)) {
				t.Errorf("hasRoundingPrecision accepted a swap that isn't unidirectional")
			}

			// The float versions used for price and volume must agree.
			f := func(x *big.Int) float64 {
				if x == nil {
					return 0
				}
				v, _ := new(big.Float).Quo(new(big.Float).SetInt(x), big.NewFloat(1e18)).Float64()
				return v
			}
			if got := isUnidirectionalV2Float(f(tc.a0In), f(tc.a0Out), f(tc.a1In), f(tc.a1Out)); got != tc.expected {
				t.Errorf("isUnidirectionalV2Float = %v, want %v", got, tc.expected)
			}
			price, volume := getSwapDataV2(UniswapSwap{Amount0In: f(tc.a0In), Amount0Out: f(tc.a0Out), Amount1In: f(tc.a1In), Amount1Out: f(tc.a1Out)})
			priceAero, volumeAero := getSwapDataAero(AerodromeV1Swap{Amount0In: f(tc.a0In), Amount0Out: f(tc.a0Out), Amount1In: f(tc.a1In), Amount1Out: f(tc.a1Out)})
			if !tc.expected && (price != 0 || volume != 0 || priceAero != 0 || volumeAero != 0) {
				t.Errorf("getSwapData returned a trade: V2 (%v, %v), Aero (%v, %v)", price, volume, priceAero, volumeAero)
			}
		})
	}
}

func TestSqrtPriceX96ToPrice(t *testing.T) {
	testCases := []struct {
		name      string
		price     float64
		decimals0 uint8
		decimals1 uint8
	}{
		{"equal decimals", 1.2345, 18, 18},
		{"USDC/WETH", 1.0 / 3000, 6, 18},
		{"WETH/USDC", 3000, 18, 6},
		{"WBTC/WETH", 25.5, 8, 18},
		{"tiny price", 1e-9, 18, 18},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sp := sqrtPriceX96FromPrice(tc.price, tc.decimals0, tc.decimals1)
			got := sqrtPriceX96ToPrice(sp, tc.decimals0, tc.decimals1)
			if math.Abs(got/tc.price-1) > 1e-9 {
				t.Errorf("got %v, want %v", got, tc.price)
			}
		})
	}

	// sqrtPriceX96 = 2^96 means a raw price of exactly 1.
	if got := sqrtPriceX96ToPrice(new(big.Int).Lsh(big.NewInt(1), 96), 18, 18); got != 1 {
		t.Errorf("2^96: got %v, want 1", got)
	}
	if got := sqrtPriceX96ToPrice(new(big.Int).Lsh(big.NewInt(1), 96), 6, 18); math.Abs(got/1e-12-1) > 1e-12 {
		t.Errorf("2^96 with decimals 6/18: got %v, want 1e-12", got)
	}
	if got := sqrtPriceX96ToPrice(nil, 18, 18); got != 0 {
		t.Errorf("nil: got %v, want 0", got)
	}
	if got := sqrtPriceX96ToPrice(big.NewInt(0), 18, 18); got != 0 {
		t.Errorf("zero: got %v, want 0", got)
	}
}

func TestCheckPriceDeviation(t *testing.T) {
	testCases := []struct {
		name         string
		execPrice    float64
		prePrice     float64
		fee          float64
		maxDeviation float64
		expectedOK   bool
	}{
		{"identical", 100, 100, 0.003, 0.05, true},
		{"small swap on 1% pool, selling token0", 99, 100, 0.01, 0, true},
		{"small swap on 1% pool, selling token1", 101, 100, 0.01, 0, true},
		{"fee exceeded without tolerance", 98.9, 100, 0.01, 0, false},
		{"within tolerance", 96, 100, 0.003, 0.05, true},
		{"flash loan sized impact", 80, 100, 0.003, 0.05, false},
		{"decimals bug", 100e12, 100, 0.003, 0.05, false},
		{"zero pre price", 100, 0, 0.003, 0.05, false},
		{"NaN pre price", 100, math.NaN(), 0.003, 0.05, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dev, ok := checkPriceDeviation(tc.execPrice, tc.prePrice, tc.fee, tc.maxDeviation)
			if ok != tc.expectedOK {
				t.Errorf("got ok=%v (deviation %v), want %v", ok, dev, tc.expectedOK)
			}
		})
	}
}

func TestFeeToFraction(t *testing.T) {
	testCases := []struct {
		fee      *big.Int
		expected float64
	}{
		{big.NewInt(500), 0.0005},
		{big.NewInt(3000), 0.003},
		{big.NewInt(10000), 0.01},
		{nil, 0},
	}
	for _, tc := range testCases {
		if got := feeToFraction(tc.fee); math.Abs(got-tc.expected) > 1e-15 {
			t.Errorf("feeToFraction(%v) = %v, want %v", tc.fee, got, tc.expected)
		}
	}
}

func TestPoolPriceTracker(t *testing.T) {
	var tr poolPriceTracker
	poolA := common.HexToAddress("0xA")
	poolB := common.HexToAddress("0xB")

	if prev := tr.swap(poolA, big.NewInt(100)); prev != nil {
		t.Fatalf("first swap: got prev %v, want nil", prev)
	}
	if prev := tr.swap(poolA, big.NewInt(200)); prev == nil || prev.Int64() != 100 {
		t.Fatalf("second swap: got prev %v, want 100", prev)
	}
	if prev := tr.swap(poolB, big.NewInt(300)); prev != nil {
		t.Fatalf("other pool: got prev %v, want nil", prev)
	}
	// Invalid prices are not stored.
	if prev := tr.swap(poolA, big.NewInt(0)); prev == nil || prev.Int64() != 200 {
		t.Fatalf("zero price: got prev %v, want 200", prev)
	}
	if prev := tr.swap(poolA, big.NewInt(400)); prev == nil || prev.Int64() != 200 {
		t.Fatalf("after zero price: got prev %v, want 200", prev)
	}
	tr.remove(poolA)
	if prev := tr.swap(poolA, big.NewInt(500)); prev != nil {
		t.Fatalf("after remove: got prev %v, want nil", prev)
	}
}
