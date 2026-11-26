package onchain

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	diaOracleV3 "github.com/diadata-org/lumina-library/contracts/lumina/diaoraclev3"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

const (
	// LivenessPollInterval is how often the Liveness API is queried.
	LivenessPollInterval = 5 * time.Second
	livenessHTTPTimeout  = 4 * time.Second
	// Grace period before the replaced client is closed, so in-flight updates can finish.
	oldClientCloseDelay = time.Minute
)

// LivenessResponse is the payload of the Liveness API, e.g.
// {"chainId":1050,"live":true,"blockNumber":64495263,"ageSeconds":1,"checkedAt":"2026-11-23T10:45:57.028682082Z"}.
type LivenessResponse struct {
	ChainID     int64     `json:"chainId"`
	Live        bool      `json:"live"`
	BlockNumber uint64    `json:"blockNumber"`
	AgeSeconds  int64     `json:"ageSeconds"`
	CheckedAt   time.Time `json:"checkedAt"`
}

// Endpoints is a consistent snapshot of the clients and bound contracts used for one oracle update.
type Endpoints struct {
	Conn            *ethclient.Client
	ConnBackup      *ethclient.Client
	Contract        *diaOracleV3.DIAOracleV3
	ContractBackup  *diaOracleV3.DIAOracleV3
	UsingBackupNode bool
}

// RPCSwitcher switches the feeder RPC between the Conduit mainnet node and the Anvil backup node
// depending on the Liveness API. All state tied to a node (client, contract binding, nonce, block number)
// is rebuilt from scratch on every switch.
type RPCSwitcher struct {
	livenessURL     string
	mainnetNode     string
	mainnetBackup   string
	anvilNode       string
	contractAddress common.Address
	chainID         int64
	account         common.Address

	httpClient  *http.Client
	checkNow    chan struct{}
	initialConn *ethclient.Client
	// Overridable for tests.
	panicFn func(msg string)

	mu             sync.RWMutex
	current        Endpoints
	onAnvil        bool
	switchedAt     time.Time
	awaitingUpdate bool // true from a switch until the first successful update afterwards
}

// NewRPCSwitcher starts on the endpoints that were already set up by the caller. Set initial.UsingBackupNode if they
// point to the Anvil node (feeder started during an outage); mainnetNode/mainnetBackup always are the Conduit nodes.
func NewRPCSwitcher(
	livenessURL string,
	mainnetNode string,
	mainnetBackup string,
	anvilNode string,
	deployedContract string,
	chainID int64,
	privateKey *ecdsa.PrivateKey,
	initial Endpoints,
) *RPCSwitcher {
	return &RPCSwitcher{
		livenessURL:     livenessURL,
		mainnetNode:     mainnetNode,
		mainnetBackup:   mainnetBackup,
		anvilNode:       anvilNode,
		contractAddress: common.HexToAddress(deployedContract),
		chainID:         chainID,
		account:         crypto.PubkeyToAddress(privateKey.PublicKey),
		httpClient:      &http.Client{Timeout: livenessHTTPTimeout},
		checkNow:        make(chan struct{}, 1),
		panicFn:         func(msg string) { panic(msg) },
		current:         initial,
		onAnvil:         initial.UsingBackupNode,
		initialConn:     initial.Conn,
	}
}

// Endpoints returns the currently active clients/contracts.
func (s *RPCSwitcher) Endpoints() Endpoints {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current
}

// Run polls the Liveness API every LivenessPollInterval until ctx is done.
func (s *RPCSwitcher) Run(ctx context.Context) {
	log.Infof("liveness - polling %s every %v (mainnet: Conduit, fallback: Anvil).", s.livenessURL, LivenessPollInterval)
	ticker := time.NewTicker(LivenessPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkOnce(ctx)
		case <-s.checkNow:
			s.checkOnce(ctx)
		}
	}
}

// TriggerCheck asks Run to query the Liveness API immediately (non-blocking, coalesces repeated requests).
func (s *RPCSwitcher) TriggerCheck() {
	select {
	case s.checkNow <- struct{}{}:
	default:
	}
}

func (s *RPCSwitcher) checkOnce(ctx context.Context) {
	resp, err := s.fetchLiveness(ctx)
	if err != nil {
		// Without an answer we cannot tell an outage from an API problem; keep the current RPC.
		log.Warnf("liveness - query failed, keeping current RPC: %v", err)
		return
	}
	s.mu.RLock()
	onAnvil := s.onAnvil
	s.mu.RUnlock()

	switch {
	case !resp.Live && !onAnvil:
		log.Warnf("liveness - Conduit reported down (block %d, age %ds). Switching to Anvil.", resp.BlockNumber, resp.AgeSeconds)
		if err := s.switchTo(true); err != nil {
			log.Errorf("liveness - switch to Anvil failed, staying on mainnet: %v", err)
		}
	case resp.Live && onAnvil:
		log.Infof("liveness - Conduit is live again (block %d). Switching back to mainnet.", resp.BlockNumber)
		if err := s.switchTo(false); err != nil {
			log.Errorf("liveness - switch to mainnet failed, staying on Anvil: %v", err)
		}
	}
}

func (s *RPCSwitcher) fetchLiveness(ctx context.Context) (*LivenessResponse, error) {
	return fetchLiveness(ctx, s.httpClient, s.livenessURL)
}

// FetchLiveness queries the Liveness API once. It is meant for the startup decision of which RPC to use,
// before a switcher exists.
func FetchLiveness(ctx context.Context, livenessURL string) (*LivenessResponse, error) {
	return fetchLiveness(ctx, &http.Client{Timeout: livenessHTTPTimeout}, livenessURL)
}

func fetchLiveness(ctx context.Context, client *http.Client, livenessURL string) (*LivenessResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, livenessURL, nil)
	if err != nil {
		return nil, err
	}
	httpResp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", httpResp.StatusCode)
	}
	var resp LivenessResponse
	if err := json.NewDecoder(httpResp.Body).Decode(&resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &resp, nil
}

// switchTo rebuilds all node-bound state against the target node. A failure to dial or to verify the chain id
// leaves the current endpoints untouched. A failure to read/verify nonce or block number is fatal (panic),
// so the feeder restarts with a clean state instead of sending transactions with a wrong nonce.
func (s *RPCSwitcher) switchTo(anvil bool) error {
	node := s.mainnetNode
	backup := s.mainnetBackup
	if anvil {
		// A fallback to the (down) mainnet makes no sense during the outage.
		node, backup = s.anvilNode, s.anvilNode
	}

	conn, err := ethclient.Dial(node)
	if err != nil {
		return fmt.Errorf("dial primary: %w", err)
	}
	connBackup := conn
	if backup != node {
		connBackup, err = ethclient.Dial(backup)
		if err != nil {
			conn.Close()
			return fmt.Errorf("dial backup: %w", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	remoteChainID, err := conn.ChainID(ctx)
	if err != nil {
		closeClients(conn, connBackup)
		return fmt.Errorf("get chain id: %w", err)
	}
	if remoteChainID.Cmp(big.NewInt(s.chainID)) != 0 {
		closeClients(conn, connBackup)
		return fmt.Errorf("chain id mismatch: node reports %s, feeder is configured for %d", remoteChainID, s.chainID)
	}

	// Reset of nonce and block number: read both fresh from the new node. The bound contract fetches the pending nonce
	// from this node for every transaction, so nothing is carried over from the previous node.
	nonce, blockNumber, err := s.freshState(ctx, conn)
	if err != nil {
		closeClients(conn, connBackup)
		s.panicFn(fmt.Sprintf("liveness - state reset on %s failed: %v", node, err))
		return err
	}

	contract, err := diaOracleV3.NewDIAOracleV3(s.contractAddress, conn)
	if err != nil {
		closeClients(conn, connBackup)
		return fmt.Errorf("bind contract: %w", err)
	}
	contractBackup := contract
	if connBackup != conn {
		contractBackup, err = diaOracleV3.NewDIAOracleV3(s.contractAddress, connBackup)
		if err != nil {
			closeClients(conn, connBackup)
			return fmt.Errorf("bind backup contract: %w", err)
		}
	}

	s.mu.Lock()
	old := s.current
	s.current = Endpoints{
		Conn:            conn,
		ConnBackup:      connBackup,
		Contract:        contract,
		ContractBackup:  contractBackup,
		UsingBackupNode: anvil,
	}
	s.onAnvil = anvil
	s.switchedAt = time.Now()
	s.awaitingUpdate = true
	s.mu.Unlock()

	log.Infof("liveness - switched to %s: pending nonce %d, block number %d.", map[bool]string{true: "Anvil", false: "mainnet"}[anvil], nonce, blockNumber)

	// The very first set of clients is owned by the caller and may be shared (e.g. with metrics); only close ours.
	time.AfterFunc(oldClientCloseDelay, func() {
		if old.Conn != nil && old.Conn != conn && !s.isInitial(old) {
			closeClients(old.Conn, old.ConnBackup)
		}
	})
	return nil
}

// isInitial reports whether ep is the endpoint set handed in by the caller (never closed by the switcher).
func (s *RPCSwitcher) isInitial(ep Endpoints) bool {
	return ep.Conn != nil && ep.Conn == s.initialConn
}

func (s *RPCSwitcher) freshState(ctx context.Context, conn *ethclient.Client) (nonce uint64, block uint64, err error) {
	pending, err := conn.PendingNonceAt(ctx, s.account)
	if err != nil {
		return 0, 0, fmt.Errorf("pending nonce: %w", err)
	}
	latest, err := conn.NonceAt(ctx, s.account, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("latest nonce: %w", err)
	}
	if pending < latest {
		return 0, 0, fmt.Errorf("inconsistent nonce: pending %d < latest %d", pending, latest)
	}
	block, err = conn.BlockNumber(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("block number: %w", err)
	}
	return pending, block, nil
}

// ReportUpdateResult is called by the executor after each update attempt. If the first update after a switch fails
// with a nonce error, the state reset did not work and the feeder is restarted via panic.
func (s *RPCSwitcher) ReportUpdateResult(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.awaitingUpdate {
		return
	}
	if err == nil {
		s.awaitingUpdate = false
		return
	}
	if isNonceError(err) {
		s.panicFn(fmt.Sprintf("liveness - nonce error after RPC switch, state reset did not work: %v", err))
	}
}

func isNonceError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"nonce too low", "nonce too high", "invalid nonce", "replacement transaction underpriced", "already known"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func closeClients(a, b *ethclient.Client) {
	if a != nil {
		a.Close()
	}
	if b != nil && b != a {
		b.Close()
	}
}
