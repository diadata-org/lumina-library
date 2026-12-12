package scrapers

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/diadata-org/lumina-library/contracts/curve/curvefifactory"
	curvefitwocryptooptimized "github.com/diadata-org/lumina-library/contracts/curve/curvefitwocrypto"
	"github.com/diadata-org/lumina-library/contracts/curve/curvelendingpool"
	"github.com/diadata-org/lumina-library/contracts/curve/curveplain"
	"github.com/diadata-org/lumina-library/contracts/curve/curvepool"
	models "github.com/diadata-org/lumina-library/models"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/event"
)

const NativeETHSentinel = "0xEeeeeEeeeEeEeeEeEeEeeEEEeeeeEeeeeeeeEEeE"

type CurvePair struct {
	OutAsset models.Asset
	InAsset  models.Asset
	OutIndex int
	InIndex  int
	Address  common.Address
	// Underlying says whether underlying_coins(i) equals the configured asset for both
	// indices. Only then do TokenExchangeUnderlying events refer to this pair's assets. In meta
	// and lending pools, underlying indices refer to different coins than coins(i).
	Underlying curveUnderlyingState
}

// curveUnderlyingState is the result of comparing underlying_coins(i) with coins(i).
type curveUnderlyingState int

const (
	underlyingUnknown  curveUnderlyingState = iota // undecided (e.g. RPC error): resolved on the next underlying swap
	underlyingMatch                                // underlying swaps refer to the pair's assets
	underlyingMismatch                             // underlying swaps refer to other coins (or the pool has none)
)

// curveGetDyFunc returns the pool's output amount for selling dx of coin i for coin j,
// evaluated at the state before the given block.
type curveGetDyFunc func(ctx context.Context, kind curveSwapKind, pool common.Address, i, j int, dx *big.Int, block uint64) (*big.Int, error)

// curveUnderlyingFunc reports whether underlying_coins(idx) of pool equals coin. A non-nil
// error means the answer is undecided (transport error), not that the pool has no such coin.
type curveUnderlyingFunc func(ctx context.Context, pool common.Address, idx int, coin common.Address) (bool, error)

// curveProbeKey identifies a spot price probe: one pool direction, per get_dy variant.
// Results, failures and backoff are all tracked per key, so a direction or get_dy variant
// that fails (e.g. get_dy_underlying reverting) doesn't affect the pool's other directions.
type curveProbeKey struct {
	pool common.Address
	kind curveSwapKind
	i, j int
}

func (k curveProbeKey) String() string {
	return fmt.Sprintf("pool %s (kind %d, %d->%d)", k.pool.Hex(), k.kind, k.i, k.j)
}

// curveUnderlyingKey identifies one pair's underlying coin check.
type curveUnderlyingKey struct {
	pool          common.Address
	outIdx, inIdx int
}

// curveProbeEntry caches a probe result for one block. A failed probe is cached as well
// (err != nil), so that later swaps of the same block don't repeat the failing call.
type curveProbeEntry struct {
	block  uint64
	dx, dy *big.Int
	err    error
}

type CurveSwap struct {
	ID        string
	Timestamp int64
	Pair      CurvePair
	Amount0   float64 // sold amount
	Amount1   float64 // bought amount
}

// CurveScraper: attached to BaseDEXScraper, only maintains poolMap + some metadata
type CurveScraper struct {
	base       *BaseDEXScraper
	poolMap    map[common.Address][]CurvePair
	exchange   string
	blockchain string
	getDy      curveGetDyFunc      // spot price probe; nil means on-chain get_dy via the REST client
	underlying curveUnderlyingFunc // underlying coin check; nil means on-chain via the REST client

	probeMu       sync.Mutex
	probeCache    map[curveProbeKey]curveProbeEntry // latest probe per direction; all swaps of a block share it
	probeFailures map[curveProbeKey]int             // consecutive probe failures per direction
	probeRetryAt  map[curveProbeKey]time.Time       // no probes for a direction before this time (backoff after failures)
	now           func() time.Time                  // clock; nil means time.Now

	underlyingMu       sync.Mutex
	underlyingFailures map[curveUnderlyingKey]int       // consecutive failed (undecided) underlying checks per pair
	underlyingRetryAt  map[curveUnderlyingKey]time.Time // no underlying check for a pair before this time
}

// clock returns the current time, from s.now if set.
func (s *CurveScraper) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

type curveHooks struct {
	s *CurveScraper
}

// ExchangeName: used by Base to read config
func (h *curveHooks) ExchangeName() string {
	return h.s.exchange
}

// EnsurePair:
//   - Base will call this once when starting a pool.
//   - We ensure all (Address,Order) for this address, and return the maximum watchdogDelay.
func (h *curveHooks) EnsurePair(
	ctx context.Context,
	base *BaseDEXScraper,
	pool models.Pool,
	lock *sync.RWMutex,
) (addr common.Address, watchdogDelay int64, err error) {
	addr = common.HexToAddress(pool.Address)

	// 1) ensure the direction corresponding to pool.Order is already in poolMap
	if err := h.s.ensurePairForPool(ctx, base, pool, lock); err != nil {
		return addr, 0, err
	}

	// 2) watchdogDelay is the WatchDogDelay of the pool itself
	watchdogDelay = pool.WatchDogDelay
	if watchdogDelay <= 0 {
		watchdogDelay = 300
	}
	return addr, watchdogDelay, nil
}

func (s *CurveScraper) ensurePairForPool(
	ctx context.Context,
	base *BaseDEXScraper,
	pool models.Pool,
	lock *sync.RWMutex,
) error {
	restClient := base.RESTClient()
	if restClient == nil {
		return fmt.Errorf("ensurePairForPool: REST client is nil")
	}

	outIdx, inIdx, err := parseIndexCode(pool.Order)
	if err != nil {
		return err
	}

	addr := common.HexToAddress(pool.Address)

	// if the direction already exists, return
	lock.RLock()
	existing := s.poolMap[addr]
	lock.RUnlock()
	for _, p := range existing {
		if p.OutIndex == outIdx && p.InIndex == inIdx {
			return nil
		}
	}

	// need to supplement this direction: get coin address + Asset from chain
	pair, err := s.buildCurvePair(ctx, restClient, addr, outIdx, inIdx)
	if err != nil {
		return err
	}

	lock.Lock()
	defer lock.Unlock()
	s.poolMap[addr] = append(s.poolMap[addr], pair)
	return nil
}

// buildCurvePair resolves the coins at outIdx/inIdx of pool and their asset metadata.
func (s *CurveScraper) buildCurvePair(
	ctx context.Context,
	client *ethclient.Client,
	addr common.Address,
	outIdx int,
	inIdx int,
) (CurvePair, error) {
	tokenOutAddr, err := coinAddressFromPool(ctx, client, addr, outIdx)
	if err != nil || tokenOutAddr == (common.Address{}) {
		return CurvePair{}, fmt.Errorf("get out-coin addr: %w", err)
	}
	tokenInAddr, err := coinAddressFromPool(ctx, client, addr, inIdx)
	if err != nil || tokenInAddr == (common.Address{}) {
		return CurvePair{}, fmt.Errorf("get in-coin addr: %w", err)
	}

	getAsset := func(a common.Address) (models.Asset, error) {
		if isNative(a) {
			return nativeAsset(s.blockchain), nil
		}
		return models.GetAsset(a, s.blockchain, client)
	}

	outAsset, err := getAsset(tokenOutAddr)
	if err != nil {
		return CurvePair{}, err
	}
	inAsset, err := getAsset(tokenInAddr)
	if err != nil {
		return CurvePair{}, err
	}

	return CurvePair{
		OutAsset:   outAsset,
		InAsset:    inAsset,
		OutIndex:   outIdx,
		InIndex:    inIdx,
		Address:    addr,
		Underlying: s.resolveUnderlying(ctx, client, addr, outIdx, inIdx, tokenOutAddr, tokenInAddr),
	}, nil
}

// resolveUnderlying compares underlying_coins with the pair's coins for both indices.
// It is called when a pair is set up and, while the result is undecided, again on underlying
// swaps. As those calls block the pool's event loop, they are bounded by curveCallTimeout, and
// after an undecided result the pair is not checked again before a backoff expires (see
// curveRetryCooldown). During the backoff, underlyingUnknown is returned without an RPC call.
func (s *CurveScraper) resolveUnderlying(
	ctx context.Context,
	client *ethclient.Client,
	pool common.Address,
	outIdx, inIdx int,
	outCoin, inCoin common.Address,
) curveUnderlyingState {
	key := curveUnderlyingKey{pool: pool, outIdx: outIdx, inIdx: inIdx}
	now := s.clock()

	s.underlyingMu.Lock()
	retryAt := s.underlyingRetryAt[key]
	s.underlyingMu.Unlock()
	if now.Before(retryAt) {
		return underlyingUnknown
	}

	check := s.underlying
	if check == nil {
		if client == nil {
			return underlyingUnknown
		}
		check = func(ctx context.Context, pool common.Address, idx int, coin common.Address) (bool, error) {
			return underlyingCoinMatchesRPC(ctx, client, pool, idx, coin)
		}
	}

	ctx, cancel := context.WithTimeout(ctx, curveCallTimeout)
	defer cancel()

	state, err := underlyingStateOf(ctx, check, pool, outIdx, inIdx, outCoin, inCoin)

	s.underlyingMu.Lock()
	if s.underlyingFailures == nil {
		s.underlyingFailures = make(map[curveUnderlyingKey]int)
		s.underlyingRetryAt = make(map[curveUnderlyingKey]time.Time)
	}
	if err != nil {
		s.underlyingFailures[key]++
		n := s.underlyingFailures[key]
		cooldown := curveRetryCooldown(n)
		s.underlyingRetryAt[key] = now.Add(cooldown)
		s.underlyingMu.Unlock()

		if n == 1 {
			log.Warnf("Curve - could not check underlying coins of pool %s (%d,%d), underlying swaps are skipped until it succeeds; retrying with backoff, further failures are logged at DEBUG: %v",
				pool.Hex(), outIdx, inIdx, err)
		} else {
			log.Debugf("Curve - underlying coin check failed (%d in a row), retrying in %v, pool=%s (%d,%d): %v",
				n, cooldown, pool.Hex(), outIdx, inIdx, err)
		}
		return underlyingUnknown
	}
	delete(s.underlyingFailures, key)
	delete(s.underlyingRetryAt, key)
	s.underlyingMu.Unlock()
	return state
}

// underlyingStateOf runs check for both indices. A non-nil error means undecided.
func underlyingStateOf(
	ctx context.Context,
	check curveUnderlyingFunc,
	pool common.Address,
	outIdx, inIdx int,
	outCoin, inCoin common.Address,
) (curveUnderlyingState, error) {
	for _, c := range []struct {
		idx  int
		coin common.Address
	}{{outIdx, outCoin}, {inIdx, inCoin}} {
		match, err := check(ctx, pool, c.idx, c.coin)
		if err != nil {
			return underlyingUnknown, fmt.Errorf("underlying_coins(%d): %w", c.idx, err)
		}
		if !match {
			return underlyingMismatch, nil
		}
	}
	return underlyingMatch, nil
}

// underlyingCoinMatchesRPC reports whether underlying_coins(idx) of pool equals coin.
// A revert (pool without underlying coins) is a definite "no". Other errors, such as
// transport errors, are returned so that the caller can retry later.
func underlyingCoinMatchesRPC(ctx context.Context, client *ethclient.Client, pool common.Address, idx int, coin common.Address) (bool, error) {
	c, err := curvepool.NewCurvepoolCaller(pool, client)
	if err != nil {
		return false, err
	}
	underlying, err := c.UnderlyingCoins(&bind.CallOpts{Context: ctx}, big.NewInt(int64(idx)))
	if err != nil {
		if isDefiniteCallFailure(err) {
			return false, nil
		}
		return false, err
	}
	return underlying == coin, nil
}

// isDefiniteCallFailure reports whether a contract call failed because of the contract
// (revert, no code, missing function returning no data) rather than because of the transport.
func isDefiniteCallFailure(err error) bool {
	if errors.Is(err, bind.ErrNoCode) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "revert") ||
		// empty return data: function missing on a contract whose fallback doesn't revert
		strings.Contains(msg, "empty string")
}

// setUnderlyingState stores the resolved underlying state of the pair (pool, outIdx, inIdx).
//
// Readers take a snapshot of the poolMap slice under RLock and iterate it after unlocking, so
// elements of a published slice must never change. The update is therefore copy-on-write: a
// modified copy replaces the slice under the lock, and existing snapshots stay untouched.
// (Appending in the ensure functions is safe as is: it only writes beyond the length of any
// existing snapshot.)
func (s *CurveScraper) setUnderlyingState(pool common.Address, outIdx, inIdx int, state curveUnderlyingState, lock *sync.RWMutex) {
	lock.Lock()
	defer lock.Unlock()
	pairs := slices.Clone(s.poolMap[pool])
	changed := false
	for k := range pairs {
		if pairs[k].OutIndex == outIdx && pairs[k].InIndex == inIdx && pairs[k].Underlying != state {
			pairs[k].Underlying = state
			changed = true
		}
	}
	if changed {
		s.poolMap[pool] = pairs
	}
}

// StartStream: Base will call this when starting a stream for an address
func (h *curveHooks) StartStream(
	ctx context.Context,
	base *BaseDEXScraper,
	addr common.Address,
	tradesChan chan models.Trade,
	lock *sync.RWMutex,
) {
	lock.RLock()
	pairs := h.s.poolMap[addr]
	lock.RUnlock()
	for _, pair := range pairs {
		log.Infof("Curve - subscribe to %s with pair %s", addr.Hex(), pair.OutAsset.Symbol+"-"+pair.InAsset.Symbol)
	}

	h.s.watchSwaps(ctx, base, addr, tradesChan, lock)
}

// OnPoolRemoved: clear poolMap when an address is removed
func (h *curveHooks) OnPoolRemoved(
	base *BaseDEXScraper,
	addr common.Address,
	lock *sync.RWMutex,
) {
	lock.Lock()
	delete(h.s.poolMap, addr)
	lock.Unlock()
}

// OnOrderChanged:
// Base thinks "the Order of this address has changed", we do it simply and roughly:
//   - clear the poolMap for this address
//   - re-ensure all Orders from the latest config
func (h *curveHooks) OnOrderChanged(
	base *BaseDEXScraper,
	addr common.Address,
	oldPool models.Pool,
	newPool models.Pool,
	branchMarketConfig string,
	lock *sync.RWMutex,
) {
	lock.Lock()
	delete(h.s.poolMap, addr)
	lock.Unlock()

	_, err := h.s.ensureAllOrdersForAddress(context.Background(), base, addr, branchMarketConfig, lock)
	if err != nil {
		log.Errorf("Curve - OnOrderChanged ensureAllOrdersForAddress %s: %v", addr.Hex(), err)
	}
}

// NewCurveScraper: Curve scraper entry, attached to BaseDEXScraper
func NewCurveScraper(
	ctx context.Context,
	exchangeName string,
	blockchain string,
	pools []models.Pool,
	tradesChannel chan models.Trade,
	branchMarketConfig string,
	wg *sync.WaitGroup,
) {
	if wg != nil {
		wg.Done()
	}

	scraper := &CurveScraper{
		poolMap:    make(map[common.Address][]CurvePair),
		exchange:   exchangeName,
		blockchain: blockchain,
	}

	hooks := &curveHooks{s: scraper}

	//let BaseDEXScraper manage: rest/ws client, watchdog, resub/unsub, config diff by address level
	scraper.base = NewBaseDEXScraper(ctx, exchangeName, blockchain, hooks, pools, tradesChannel, branchMarketConfig, nil)
}

// ensureAllOrdersForAddress:
//   - find all (Address,Order) for the same address from config
//   - call ensurePairInPoolMap for each
//   - return the maximum WatchDogDelay for this address
func (s *CurveScraper) ensureAllOrdersForAddress(
	ctx context.Context,
	base *BaseDEXScraper,
	addr common.Address,
	branchMarketConfig string,
	lock *sync.RWMutex,
) (maxDelay int64, err error) {
	ex := s.exchange

	pools, err := models.PoolsFromConfigFile(ex, branchMarketConfig)
	if err != nil {
		return 0, fmt.Errorf("load pools for %s: %w", ex, err)
	}

	target := strings.ToLower(addr.Hex())
	found := false

	for _, p := range pools {
		if strings.ToLower(p.Address) != target {
			continue
		}
		found = true

		if e := s.ensurePairInPoolMap(ctx, base, p, lock); e != nil {
			log.Errorf("Curve - ensurePairInPoolMap %s#%d: %v", p.Address, p.Order, e)
			continue
		}

		d := p.WatchDogDelay
		if d <= 0 {
			d = 300
		}
		if d > maxDelay {
			maxDelay = d
		}
	}

	if !found {
		return 0, fmt.Errorf("no config entries for pool %s", addr.Hex())
	}
	if maxDelay <= 0 {
		maxDelay = 300
	}
	return maxDelay, nil
}

// ensurePairInPoolMap: ensure the CurvePair corresponding to a (Address,Order) is already in poolMap
func (s *CurveScraper) ensurePairInPoolMap(
	ctx context.Context,
	base *BaseDEXScraper,
	pool models.Pool,
	lock *sync.RWMutex,
) error {
	outIdx, inIdx, err := parseIndexCode(pool.Order)
	if err != nil {
		return err
	}
	addr := common.HexToAddress(pool.Address)

	lock.RLock()
	existing := s.poolMap[addr]
	lock.RUnlock()
	for _, p := range existing {
		if p.InIndex == inIdx && p.OutIndex == outIdx {
			return nil
		}
	}

	client := base.RESTClient()
	if client == nil {
		return fmt.Errorf("nil REST client for Curve")
	}

	pair, err := s.buildCurvePair(ctx, client, addr, outIdx, inIdx)
	if err != nil {
		return err
	}

	lock.Lock()
	s.poolMap[addr] = append(s.poolMap[addr], pair)
	lock.Unlock()

	return nil
}

// Swap subscription & processing logic

// curveSwapKind identifies the event (and hence the pool interface) a swap came from.
// It determines which get_dy variant is used to probe the pool's spot price.
type curveSwapKind int

const (
	curveKindPool       curveSwapKind = iota // TokenExchange(int128 ids): get_dy(int128,int128,uint256)
	curveKindFactory                         // TokenExchange(uint256 ids): get_dy(uint256,uint256,uint256)
	curveKindTwoCrypto                       // twocrypto-optimized TokenExchange: get_dy(uint256,uint256,uint256)
	curveKindUnderlying                      // TokenExchangeUnderlying: get_dy_underlying(int128,int128,uint256)
)

type rawSwapData struct {
	addr        common.Address
	soldID      int
	boughtID    int
	sold        *big.Int
	bought      *big.Int
	swapID      string
	kind        curveSwapKind
	blockNumber uint64
	removed     bool // log reverted by a chain reorg
}

func newRawSwapData(raw types.Log, soldID, boughtID, sold, bought *big.Int, kind curveSwapKind) rawSwapData {
	return rawSwapData{
		addr:        raw.Address,
		soldID:      int(soldID.Int64()),
		boughtID:    int(boughtID.Int64()),
		sold:        sold,
		bought:      bought,
		swapID:      raw.TxHash.Hex(),
		kind:        kind,
		blockNumber: raw.BlockNumber,
		removed:     raw.Removed,
	}
}

func (s *CurveScraper) extractSwapData(ev interface{}) (rawSwapData, error) {
	switch e := ev.(type) {
	case curvepool.CurvepoolTokenExchange:
		return newRawSwapData(e.Raw, e.SoldId, e.BoughtId, e.TokensSold, e.TokensBought, curveKindPool), nil
	case curvefifactory.CurvefifactoryTokenExchange:
		return newRawSwapData(e.Raw, e.SoldId, e.BoughtId, e.TokensSold, e.TokensBought, curveKindFactory), nil
	case curvefitwocryptooptimized.CurvefitwocryptooptimizedTokenExchange:
		return newRawSwapData(e.Raw, e.SoldId, e.BoughtId, e.TokensSold, e.TokensBought, curveKindTwoCrypto), nil
	case curvepool.CurvepoolTokenExchangeUnderlying:
		return newRawSwapData(e.Raw, e.SoldId, e.BoughtId, e.TokensSold, e.TokensBought, curveKindUnderlying), nil
	default:
		return rawSwapData{}, fmt.Errorf("unknown swap type")
	}
}

type curveFeeds struct {
	Sink           chan *curvepool.CurvepoolTokenExchange
	Sub            event.Subscription
	factorySink    chan *curvefifactory.CurvefifactoryTokenExchange
	factorySub     event.Subscription
	twoSink        chan *curvefitwocryptooptimized.CurvefitwocryptooptimizedTokenExchange
	twoSub         event.Subscription
	underlyingSink chan *curvepool.CurvepoolTokenExchangeUnderlying
	underlyingSub  event.Subscription
}

func (s *CurveScraper) GetSwapsChannel(
	base *BaseDEXScraper,
	address common.Address,
) (*curveFeeds, error) {
	wsClient := base.WSClient()
	if wsClient == nil {
		return nil, fmt.Errorf("nil WS client for Curve")
	}

	filterer, err := curvepool.NewCurvepoolFilterer(address, wsClient)
	if err != nil {
		return nil, fmt.Errorf("curvepool filterer: %v", err)
	}

	curvefiFactoryFilterer, err := curvefifactory.NewCurvefifactoryFilterer(address, wsClient)
	if err != nil {
		return nil, fmt.Errorf("curvefifactory filterer: %v", err)
	}

	filtererTwoCrypto, err := curvefitwocryptooptimized.NewCurvefitwocryptooptimizedFilterer(address, wsClient)
	if err != nil {
		return nil, fmt.Errorf("curvefitwocryptooptimized filterer: %v", err)
	}

	sinks := &curveFeeds{
		Sink:           make(chan *curvepool.CurvepoolTokenExchange),
		factorySink:    make(chan *curvefifactory.CurvefifactoryTokenExchange),
		twoSink:        make(chan *curvefitwocryptooptimized.CurvefitwocryptooptimizedTokenExchange),
		underlyingSink: make(chan *curvepool.CurvepoolTokenExchangeUnderlying),
	}

	var start *uint64
	// Backfill 20 blocks (~5 minutes on Ethereum mainnet) to capture swaps that occurred during websocket reconnection
	const blocksToBackfill = uint64(20)

	restClient := base.RESTClient()
	if restClient == nil {
		log.Warn("Curve - nil REST client, subscribe from latest (no backfill).")
	} else if hdr, err := restClient.HeaderByNumber(context.Background(), nil); err != nil {
		log.Warnf("Curve - header fetch failed (%v), subscribe from latest (no backfill).", err)
	} else if n := hdr.Number.Uint64(); n > blocksToBackfill {
		sb := n - blocksToBackfill
		start = &sb
	}

	okCount := 0

	if sub, err := filterer.WatchTokenExchange(&bind.WatchOpts{Start: start}, sinks.Sink, nil); err == nil {
		sinks.Sub = sub
		okCount++
	}
	if curvefiFactorySub, err := curvefiFactoryFilterer.WatchTokenExchange(&bind.WatchOpts{Start: start}, sinks.factorySink, nil); err == nil {
		sinks.factorySub = curvefiFactorySub
		okCount++
	}
	if subTwoCrypto, err := filtererTwoCrypto.WatchTokenExchange(&bind.WatchOpts{Start: start}, sinks.twoSink, nil); err == nil {
		sinks.twoSub = subTwoCrypto
		okCount++
	}
	if subUnderlying, err := filterer.WatchTokenExchangeUnderlying(&bind.WatchOpts{Start: start}, sinks.underlyingSink, nil); err == nil {
		sinks.underlyingSub = subUnderlying
		okCount++
	}

	if okCount == 0 {
		return nil, fmt.Errorf("failed to establish any subscriptions")
	}

	return sinks, nil
}

// watch swaps for a given address
func (s *CurveScraper) watchSwaps(
	ctx context.Context,
	base *BaseDEXScraper,
	address common.Address,
	tradesChannel chan models.Trade,
	lock *sync.RWMutex,
) {
	feeds, err := s.GetSwapsChannel(base, address)
	if err != nil {
		log.Error("Curve - failed to get swaps channel: ", err)
		return
	}

	var (
		subErr, factorySubErr, twoSubErr, underlyingSubErr <-chan error
	)

	if feeds.Sub != nil {
		subErr = feeds.Sub.Err()
	}
	if feeds.factorySub != nil {
		factorySubErr = feeds.factorySub.Err()
	}
	if feeds.twoSub != nil {
		twoSubErr = feeds.twoSub.Err()
	}
	if feeds.underlyingSub != nil {
		underlyingSubErr = feeds.underlyingSub.Err()
	}

	go func() {
		defer func() {
			if feeds.Sub != nil {
				feeds.Sub.Unsubscribe()
			}
			if feeds.factorySub != nil {
				feeds.factorySub.Unsubscribe()
			}
			if feeds.twoSub != nil {
				feeds.twoSub.Unsubscribe()
			}
			if feeds.underlyingSub != nil {
				feeds.underlyingSub.Unsubscribe()
			}
		}()

		for {
			select {
			case rawSwap, ok := <-feeds.Sink:
				if ok {
					s.handleRawSwap(ctx, *rawSwap, base, address, lock, tradesChannel)
				} else {
					base.SubscribeChannel() <- address
					return
				}

			case rawSwapCurvefiFactory, ok := <-feeds.factorySink:
				if ok {
					s.handleRawSwap(ctx, *rawSwapCurvefiFactory, base, address, lock, tradesChannel)
				} else {
					base.SubscribeChannel() <- address
					return
				}

			case rawSwapTwoCrypto, ok := <-feeds.twoSink:
				if ok {
					s.handleRawSwap(ctx, *rawSwapTwoCrypto, base, address, lock, tradesChannel)
				} else {
					base.SubscribeChannel() <- address
					return
				}

			case rawSwapUnderlying, ok := <-feeds.underlyingSink:
				if ok {
					s.handleRawSwap(ctx, *rawSwapUnderlying, base, address, lock, tradesChannel)
				} else {
					base.SubscribeChannel() <- address
					return
				}

			case err := <-subErr:
				log.Errorf("Curve - subscription error for pool %s: %v", address.Hex(), err)
				base.SubscribeChannel() <- address
				return
			case err := <-factorySubErr:
				log.Errorf("Curve - factory subscription error for pool %s: %v", address.Hex(), err)
				base.SubscribeChannel() <- address
				return
			case err := <-twoSubErr:
				log.Errorf("Curve - twoCrypto subscription error for pool %s: %v", address.Hex(), err)
				base.SubscribeChannel() <- address
				return
			case err := <-underlyingSubErr:
				log.Errorf("Curve - underlying subscription error for pool %s: %v", address.Hex(), err)
				base.SubscribeChannel() <- address
				return

			case <-ctx.Done():
				log.Debugf("Curve - Shutting down watchSwaps for %s", address.Hex())
				return
			}
		}
	}()
}

// handle different event types uniformly
func (s *CurveScraper) handleRawSwap(
	ctx context.Context,
	ev interface{},
	base *BaseDEXScraper,
	address common.Address,
	lock *sync.RWMutex,
	tradesChannel chan models.Trade,
) {
	swapData, err := s.extractSwapData(ev)
	if err != nil {
		log.Error("Curve - error normalizing swap: ", err)
		return
	}
	// Any event proves the subscription is alive, including swaps dropped below.
	base.UpdateLastTradeTime(address, time.Now(), lock)

	if swapData.removed {
		return
	}

	minRawAmount, maxPriceDeviation := swapSanityConfig()
	if !hasRoundingPrecision(swapData.sold, swapData.bought, minRawAmount) {
		log.Debugf("Curve - skip swap with rounding-distorted price (sold=%v, bought=%v), pool=%s",
			swapData.sold, swapData.bought, swapData.addr.Hex())
		return
	}

	lock.RLock()
	pairs := s.poolMap[swapData.addr]
	lock.RUnlock()

	if len(pairs) == 0 {
		return
	}

	pair, ok := findPairByIdx(pairs, swapData.soldID, swapData.boughtID)
	if !ok {
		return
	}

	// Underlying indices refer to underlying_coins, which differ from coins(i) in meta and
	// lending pools. Processing them would attribute the trade to the wrong assets/decimals.
	if swapData.kind == curveKindUnderlying {
		state := pair.Underlying
		if state == underlyingUnknown {
			state = s.resolveUnderlying(ctx, base.RESTClient(), swapData.addr, pair.OutIndex, pair.InIndex,
				common.HexToAddress(pair.OutAsset.Address), common.HexToAddress(pair.InAsset.Address))
			if state != underlyingUnknown {
				s.setUnderlyingState(swapData.addr, pair.OutIndex, pair.InIndex, state, lock)
			}
		}
		if state != underlyingMatch {
			log.Debugf("Curve - skip underlying swap: underlying coins differ from pair %s-%s (or undecided), pool=%s, tx=%s",
				pair.OutAsset.Symbol, pair.InAsset.Symbol, swapData.addr.Hex(), swapData.swapID)
			return
		}
	}

	// Compare the execution price with the pool's spot price before the swap's block.
	// Fail open: an unavailable reference price must not stop the feed.
	// Probe failures are logged (and backed off) inside spotProbe.
	if dx, dy, err := s.spotProbe(ctx, base, swapData, minRawAmount); err != nil {
		log.Tracef("Curve - no spot price, skipping deviation check, pool=%s, tx=%s: %v", swapData.addr.Hex(), swapData.swapID, err)
	} else if deviation := curveSpotDeviation(swapData.sold, swapData.bought, dx, dy); deviation > maxPriceDeviation {
		log.Warnf("Curve - skip swap deviating from pool spot price: deviation=%.4f, sold=%v, bought=%v, probe dx=%v dy=%v, pool=%s, tx=%s",
			deviation, swapData.sold, swapData.bought, dx, dy, swapData.addr.Hex(), swapData.swapID)
		return
	}

	var decSold, decBought int
	switch swapData.soldID {
	case pair.InIndex:
		decSold = int(pair.InAsset.Decimals)
	case pair.OutIndex:
		decSold = int(pair.OutAsset.Decimals)
	}
	switch swapData.boughtID {
	case pair.OutIndex:
		decBought = int(pair.OutAsset.Decimals)
	case pair.InIndex:
		decBought = int(pair.InAsset.Decimals)
	}

	soldAmt, _ := new(big.Float).Quo(
		new(big.Float).SetInt(swapData.sold),
		new(big.Float).SetFloat64(math.Pow10(decSold)),
	).Float64()
	boughtAmt, _ := new(big.Float).Quo(
		new(big.Float).SetInt(swapData.bought),
		new(big.Float).SetFloat64(math.Pow10(decBought)),
	).Float64()

	normalizedSwap := CurveSwap{
		ID:        swapData.swapID,
		Timestamp: time.Now().Unix(),
		Pair:      pair,
		Amount0:   soldAmt,
		Amount1:   boughtAmt,
	}

	s.processSwap(normalizedSwap, base, address, lock, tradesChannel)
}

// only process swaps in the InIndex -> OutIndex direction
func (s *CurveScraper) processSwap(
	swap CurveSwap,
	base *BaseDEXScraper,
	address common.Address,
	lock *sync.RWMutex,
	tradesChannel chan models.Trade,
) {
	price, volume := getSwapDataCurve(swap)
	if volume == 0 || math.IsNaN(volume) || math.IsInf(volume, 0) ||
		price == 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		log.Debugf("Curve - skip invalid price/volume, tx=%s", swap.ID)
		return
	}

	t := makeCurveTrade(
		swap.Pair,
		price,
		volume,
		time.Unix(swap.Timestamp, 0),
		address,
		swap.ID,
		s.exchange,
		s.blockchain,
	)

	tradesChannel <- t
	logTrade(t)
}

func getSwapDataCurve(swap CurveSwap) (price float64, volume float64) {
	volume = swap.Amount1
	if volume == 0 || math.IsNaN(volume) || math.IsInf(volume, 0) {
		return math.NaN(), volume
	}
	price = swap.Amount0 / swap.Amount1
	if price == 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		return math.NaN(), volume
	}
	return
}

func makeCurveTrade(
	pair CurvePair,
	price float64,
	volume float64,
	timestamp time.Time,
	address common.Address,
	foreignTradeID string,
	exchangeName string,
	blockchain string,
) models.Trade {
	token0 := pair.OutAsset
	token1 := pair.InAsset
	return models.Trade{
		Price:          price,
		Volume:         volume,
		BaseToken:      token1,
		QuoteToken:     token0,
		Time:           timestamp,
		PoolAddress:    address.Hex(),
		ForeignTradeID: foreignTradeID,
		Exchange:       models.Exchange{Name: exchangeName, Blockchain: blockchain},
	}
}

// Order is two digits, e.g. 01 / 10 / 12 / 21
func parseIndexCode(code int) (outIdx, inIdx int, err error) {
	s := fmt.Sprintf("%02d", code)
	if len(s) != 2 {
		return 0, 0, fmt.Errorf("index code must be 2 digits, got: %s", s)
	}

	outIdx = int(s[0] - '0')
	inIdx = int(s[1] - '0')
	if outIdx < 0 || inIdx < 0 || outIdx == inIdx {
		return 0, 0, fmt.Errorf("invalid index code: %s", s)
	}
	return
}

// find the pair where InIndex->OutIndex == soldID->boughtID
func findPairByIdx(
	pairs []CurvePair,
	soldID int,
	boughtID int,
) (CurvePair, bool) {
	for _, pair := range pairs {
		if pair.InIndex == soldID && pair.OutIndex == boughtID {
			return pair, true
		}
	}
	return CurvePair{}, false
}

// try to resolve coin address from pool+idx
func coinAddressFromPool(
	ctx context.Context,
	client *ethclient.Client,
	pool common.Address,
	idx int,
) (common.Address, error) {
	bi := big.NewInt(int64(idx))

	// 1) common curvepool
	if c, err := curvepool.NewCurvepool(pool, client); err == nil {
		if addr, err := c.Coins(&bind.CallOpts{Context: ctx}, bi); err == nil && addr != (common.Address{}) {
			return addr, nil
		}
		if addr, err := c.UnderlyingCoins(&bind.CallOpts{Context: ctx}, bi); err == nil && addr != (common.Address{}) {
			return addr, nil
		}
	}

	// 2) TwoCrypto optimized pool
	if c2, err := curvefitwocryptooptimized.NewCurvefitwocryptooptimized(pool, client); err == nil {
		if addr, err := c2.Coins(&bind.CallOpts{Context: ctx}, bi); err == nil && addr != (common.Address{}) {
			return addr, nil
		}
	}

	// 3) Plain pool
	if c3, err := curveplain.NewCurveplain(pool, client); err == nil {
		if addr, err := c3.Coins(&bind.CallOpts{Context: ctx}, bi); err == nil && addr != (common.Address{}) {
			return addr, nil
		}
	}

	// 4) Factory-deployed pool (e.g. metapool factory)
	if c4, err := curvefifactory.NewCurvefifactory(pool, client); err == nil {
		if addr, err := c4.Coins(&bind.CallOpts{Context: ctx}, bi); err == nil && addr != (common.Address{}) {
			return addr, nil
		}
	}

	// 5) Lending pool
	if c5, err := curvelendingpool.NewCurvelendingpool(pool, client); err == nil {
		if addr, err := c5.Coins(&bind.CallOpts{Context: ctx}, bi); err == nil && addr != (common.Address{}) {
			return addr, nil
		}
		if addr, err := c5.UnderlyingCoins(&bind.CallOpts{Context: ctx}, bi); err == nil && addr != (common.Address{}) {
			return addr, nil
		}
	}

	return common.Address{}, fmt.Errorf("cannot resolve coin at index %d for pool %s", idx, pool.Hex())
}

func isNative(addr common.Address) bool {
	return strings.EqualFold(addr.Hex(), NativeETHSentinel)
}

func nativeAsset(chain string) models.Asset {
	return models.Asset{
		Symbol:     "ETH",
		Name:       "Ether",
		Address:    NativeETHSentinel,
		Decimals:   18,
		Blockchain: chain,
	}
}

// curveProbeMaxDivisor caps how much smaller than the swap the spot price probe is.
const curveProbeMaxDivisor = 1000

// curveCallTimeout bounds blocking RPC calls made while processing a swap (get_dy probe,
// underlying coin check). It is short, as such calls block the pool's event loop.
const curveCallTimeout = 2 * time.Second

// curveProbeWarnAfter is the number of consecutive probe failures of a pool after which a
// single WARN is logged. Other failures are logged at DEBUG, as a pool whose get_dy doesn't
// match its event kind fails on every swap.
const curveProbeWarnAfter = 3

// After a failed call (get_dy probe, underlying coin check), the call is not retried for a
// cooldown that doubles with each consecutive failure, from curveRetryCooldownMin up to
// curveRetryCooldownMax. During an RPC outage this keeps swaps from each blocking the pool's
// event loop for curveCallTimeout, and a call that never works costs one attempt per
// curveRetryCooldownMax.
const (
	curveRetryCooldownMin = 5 * time.Second
	curveRetryCooldownMax = 5 * time.Minute
)

// errCurveProbeSkipped means no probe was attempted because of a recent failure.
var errCurveProbeSkipped = errors.New("spot price probe skipped after recent failure")

// curveRetryCooldown returns the backoff after the given number of consecutive failures.
func curveRetryCooldown(failures int) time.Duration {
	d := curveRetryCooldownMin
	for k := 1; k < failures && d < curveRetryCooldownMax; k++ {
		d *= 2
	}
	if d > curveRetryCooldownMax {
		d = curveRetryCooldownMax
	}
	return d
}

// curveProbeAmount returns the sold-side amount used to probe the pool's spot price: a
// fraction of the swap (at most 1/curveProbeMaxDivisor), so the probe has negligible price
// impact, but large enough that both sides stay at least minRaw and the probe itself is not
// distorted by rounding. sold and bought are expected to be at least minRaw.
func curveProbeAmount(sold, bought, minRaw *big.Int) *big.Int {
	floor := minRaw
	if floor == nil || floor.Sign() <= 0 {
		floor = big.NewInt(1)
	}
	k := big.NewInt(curveProbeMaxDivisor)
	if q := new(big.Int).Quo(sold, floor); q.Cmp(k) < 0 {
		k = q
	}
	if q := new(big.Int).Quo(bought, floor); q.Cmp(k) < 0 {
		k = q
	}
	if k.Sign() <= 0 {
		k = big.NewInt(1)
	}
	return new(big.Int).Quo(sold, k)
}

// curveSpotDeviation returns the relative deviation of the swap's execution price sold/bought
// from the probed spot price dx/dy. Both are ratios of raw amounts of the same coins, so the
// decimals cancel. As get_dy includes the pool fee, no fee allowance is needed.
func curveSpotDeviation(sold, bought, dx, dy *big.Int) float64 {
	if bought == nil || dx == nil || dy == nil || bought.Sign() <= 0 || dx.Sign() <= 0 || dy.Sign() <= 0 {
		return math.Inf(1)
	}
	num := new(big.Float).SetPrec(256).SetInt(new(big.Int).Mul(sold, dy))
	den := new(big.Float).SetPrec(256).SetInt(new(big.Int).Mul(bought, dx))
	ratio, _ := new(big.Float).Quo(num, den).Float64()
	return math.Abs(ratio - 1)
}

// spotProbe returns the probe amounts (dx, dy) describing the pool's spot price before the
// swap's block. Results are cached per direction and block, so all swaps of one block cost a
// single RPC call. Note that later swaps of a block are thus compared with the state before
// the block, including the impact of earlier swaps in the same block.
//
// Failures are cached for the block too, and put the direction into a backoff (see
// curveRetryCooldown) during which errCurveProbeSkipped is returned without an RPC call.
// During a full RPC outage, each direction thus costs one timed-out call per cooldown.
func (s *CurveScraper) spotProbe(ctx context.Context, base *BaseDEXScraper, swap rawSwapData, minRaw *big.Int) (dx, dy *big.Int, err error) {
	key := curveProbeKey{pool: swap.addr, kind: swap.kind, i: swap.soldID, j: swap.boughtID}
	now := s.clock()

	s.probeMu.Lock()
	entry, cached := s.probeCache[key]
	retryAt := s.probeRetryAt[key]
	s.probeMu.Unlock()
	if cached && swap.blockNumber > 0 && entry.block == swap.blockNumber {
		if entry.err != nil {
			return nil, nil, errCurveProbeSkipped
		}
		return entry.dx, entry.dy, nil
	}
	if now.Before(retryAt) {
		return nil, nil, errCurveProbeSkipped
	}

	dx = curveProbeAmount(swap.sold, swap.bought, minRaw)
	dy, err = s.probeDy(ctx, base, swap, dx)

	s.probeMu.Lock()
	if s.probeCache == nil {
		s.probeCache = make(map[curveProbeKey]curveProbeEntry)
		s.probeFailures = make(map[curveProbeKey]int)
		s.probeRetryAt = make(map[curveProbeKey]time.Time)
	}
	if err != nil {
		s.probeCache[key] = curveProbeEntry{block: swap.blockNumber, err: err}
		s.probeFailures[key]++
		n := s.probeFailures[key]
		cooldown := curveRetryCooldown(n)
		s.probeRetryAt[key] = now.Add(cooldown)
		s.probeMu.Unlock()

		if n == curveProbeWarnAfter {
			log.Warnf("Curve - spot price probe for %s failed %d times in a row, skipping deviation checks with backoff; further failures are logged at DEBUG: %v",
				key, n, err)
		} else {
			log.Debugf("Curve - spot price probe failed (%d in a row), skipping deviation checks for %v, %s, tx=%s: %v",
				n, cooldown, key, swap.swapID, err)
		}
		return nil, nil, err
	}

	s.probeCache[key] = curveProbeEntry{block: swap.blockNumber, dx: dx, dy: dy}
	n := s.probeFailures[key]
	delete(s.probeFailures, key)
	delete(s.probeRetryAt, key)
	s.probeMu.Unlock()

	if n >= curveProbeWarnAfter {
		log.Infof("Curve - spot price probe for %s works again after %d failures", key, n)
	}
	return dx, dy, nil
}

// probeDy queries get_dy (or get_dy_underlying) for the swap's direction at the state before
// the swap's block.
func (s *CurveScraper) probeDy(ctx context.Context, base *BaseDEXScraper, swap rawSwapData, dx *big.Int) (*big.Int, error) {
	ctx, cancel := context.WithTimeout(ctx, curveCallTimeout)
	defer cancel()

	getDy := s.getDy
	if getDy == nil {
		client := base.RESTClient()
		if client == nil {
			return nil, fmt.Errorf("nil REST client")
		}
		getDy = func(ctx context.Context, kind curveSwapKind, pool common.Address, i, j int, dx *big.Int, block uint64) (*big.Int, error) {
			return curveGetDyRPC(ctx, client, kind, pool, i, j, dx, block)
		}
	}
	return getDy(ctx, swap.kind, swap.addr, swap.soldID, swap.boughtID, dx, swap.blockNumber)
}

// curveGetDyRPC calls the get_dy variant matching kind on pool at block-1.
// The ABI selector of get_dy depends on the index type (int128 vs uint256), which matches
// the index type of the pool's TokenExchange event and hence its kind.
func curveGetDyRPC(
	ctx context.Context,
	client *ethclient.Client,
	kind curveSwapKind,
	pool common.Address,
	i, j int,
	dx *big.Int,
	block uint64,
) (*big.Int, error) {
	opts := &bind.CallOpts{Context: ctx}
	if block > 0 {
		opts.BlockNumber = new(big.Int).SetUint64(block - 1)
	}
	bi, bj := big.NewInt(int64(i)), big.NewInt(int64(j))

	switch kind {
	case curveKindPool, curveKindUnderlying:
		c, err := curvepool.NewCurvepoolCaller(pool, client)
		if err != nil {
			return nil, err
		}
		if kind == curveKindUnderlying {
			return c.GetDyUnderlying(opts, bi, bj, dx)
		}
		return c.GetDy(opts, bi, bj, dx)
	case curveKindFactory:
		c, err := curvefifactory.NewCurvefifactoryCaller(pool, client)
		if err != nil {
			return nil, err
		}
		return c.GetDy(opts, bi, bj, dx)
	case curveKindTwoCrypto:
		c, err := curvefitwocryptooptimized.NewCurvefitwocryptooptimizedCaller(pool, client)
		if err != nil {
			return nil, err
		}
		return c.GetDy(opts, bi, bj, dx)
	default:
		return nil, fmt.Errorf("unknown curve swap kind %d", kind)
	}
}
