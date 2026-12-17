package blockchain

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"

	"platarium-gateway-go/internal/core"
	"platarium-gateway-go/internal/txpool"
)

// ErrL2ConfirmTOCTOU is returned when pending mutated after Core apply succeeded.
var ErrL2ConfirmTOCTOU = errors.New("L2ConfirmBlock TOCTOU")

// ErrExplorerPersistAfterApply is returned when Core apply succeeded but explorer
// persistChain failed; explorer was fully undone and txs requeued. Handlers must
// not treat this as a pre-apply failure (no AbandonPendingBlock).
var ErrExplorerPersistAfterApply = errors.New("explorer persist after apply")

// IsL2ConfirmTOCTOU reports post-apply fence failures (must not requeue to mempool).
func IsL2ConfirmTOCTOU(err error) bool {
	return errors.Is(err, ErrL2ConfirmTOCTOU)
}

// IsExplorerPersistAfterApply reports persist-after-apply failures (explorer already undone).
func IsExplorerPersistAfterApply(err error) bool {
	return errors.Is(err, ErrExplorerPersistAfterApply)
}

// Transaction represents a blockchain transaction.
// Core-signed TX: set SigMain, SigDerived, Asset, AmountUplp, FeeUplp (Value/Fee kept for display).
type Transaction struct {
	Hash            string `json:"hash"`
	From            string `json:"from"`
	To              string `json:"to"`
	Value           string `json:"value"`
	Fee             string `json:"fee"`
	Nonce           int    `json:"nonce"`
	Timestamp       int64  `json:"timestamp"`
	Type            string `json:"type"`
	AssetType       string `json:"assetType"`
	ContractAddress string `json:"contractAddress,omitempty"`
	// Core format (for real validation and signed demo TX)
	SigMain     string   `json:"sig_main,omitempty"`
	SigDerived  string   `json:"sig_derived,omitempty"`
	PubMain     string   `json:"pub_main,omitempty"`
	PubDerived  string   `json:"pub_derived,omitempty"`
	Asset       string   `json:"asset,omitempty"`    // "PLP" or "Token:XXX"
	AmountUplp  uint64   `json:"amount,omitempty"`   // amount in minimal units
	FeeUplp     uint64   `json:"fee_uplp,omitempty"` // fee in μPLP
	Reads       []string `json:"reads,omitempty"`
	Writes      []string `json:"writes,omitempty"`
	BlockNumber int64    `json:"blockNumber,omitempty"`
	// Generic escrow (opaque financial settlement; no social graph)
	RequestIDHash    string `json:"request_id_hash,omitempty"`
	EscrowID         string `json:"escrow_id,omitempty"`
	Purpose          string `json:"purpose,omitempty"`
	ExpiresAt        int64  `json:"expires_at,omitempty"`
	SettleOutcome    *uint8 `json:"settle_outcome,omitempty"`
	SettleOutcomeKey string `json:"settle_outcome_key,omitempty"`
	SettlePayee      string `json:"settle_payee,omitempty"`
	SettleNode       string `json:"settle_node,omitempty"`
}

// BlockRecord is a record for analytics (block number from 0, time, tx count, fees, L1/L2 votes, duration, miners).
type BlockRecord struct {
	BlockNumber         int64           `json:"blockNumber"`
	Timestamp           int64           `json:"timestamp"`
	TxHashes            []string        `json:"txHashes"`
	TxCount             int             `json:"txCount"`
	TotalFees           int64           `json:"totalFees"`
	BlockHash           string          `json:"blockHash,omitempty"`
	MerkleRoot          string          `json:"merkleRoot,omitempty"`
	StateRoot           string          `json:"stateRoot,omitempty"`
	PreviousHash        string          `json:"previousHash,omitempty"`
	ProducerNodeID      string          `json:"producerNodeId,omitempty"`
	L1Yes               int             `json:"l1Yes,omitempty"`
	L1No                int             `json:"l1No,omitempty"`
	L2Yes               int             `json:"l2Yes,omitempty"`
	L2No                int             `json:"l2No,omitempty"`
	DurationMs          int             `json:"durationMs,omitempty"`
	L1BeneficiaryNodeId string          `json:"l1BeneficiaryNodeId,omitempty"`
	L2ConfirmerNodeId   string          `json:"l2ConfirmerNodeId,omitempty"`
	L1Votes             map[string]bool `json:"l1Votes,omitempty"` // nodeId -> voted yes (L1 consensus log)
	L2Votes             map[string]bool `json:"l2Votes,omitempty"` // nodeId -> voted yes (L2 consensus log)
}

// Blockchain represents the blockchain interface
type Blockchain struct {
	mu                 sync.RWMutex
	ledger             *core.LedgerService
	rocks              *core.RocksStoreClient
	transactions       map[string]*Transaction
	mempool            []*Transaction
	pendingBlock       []*Transaction // L1 collected → awaiting L2 confirmation
	// pendingClockTS is the block timestamp the proposer chose for pendingBlock (0 = none).
	// It is the deal clock Core runs the block with, so it must also be the timestamp in
	// the block header that peers receive.
	pendingClockTS     int64
	addressTxs         map[string][]*Transaction
	lastTx             *Transaction
	blockCounter       int64
	blockHistory       []BlockRecord
	totalFeesCollected int64 // total fees from all confirmed TX
	chainFile          string
	txPool             *txpool.Store
	// durableHead is the highest block number loaded or saved in chain.json.
	// A restart must not persist a lower head over that snapshot.
	durableHead      int64
	confirmedHashes  map[string]bool // hashes already in a confirmed block (guards re-admission)
	dagCommitDigests []string        // last DAG batch-commit order for L2 apply
	dagCommitAnchor  string
	// rocksHeadProbe overrides Rocks tip for read-path tip-freeze tests (#57).
	rocksHeadProbe func() (gatewayHead int64, ok bool)
	// explorerOnlyConfirm allows AddConfirmedBlock without a Core ledger (peer unit tests #61–#66).
	explorerOnlyConfirm bool
	// peerConfirmInject injects peer-confirm failures before durable Rocks (#61).
	peerConfirmInject PeerConfirmInject
}

// PeerConfirmInject names injectable peer AddConfirmedBlock failure sites (#61).
type PeerConfirmInject string

const (
	// PeerInjectNone disables injection.
	PeerInjectNone PeerConfirmInject = ""
	// PeerInjectExplorerWrite fails after in-memory explorer apply, before chain.json persist.
	PeerInjectExplorerWrite PeerConfirmInject = "explorer_write"
)

// SetExplorerOnlyConfirm allows peer confirm without Core ledger (unit tests).
func (bc *Blockchain) SetExplorerOnlyConfirm(ok bool) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	bc.explorerOnlyConfirm = ok
}

// SetPeerConfirmInject arms a peer-confirm failure injection point (tests / #61).
func (bc *Blockchain) SetPeerConfirmInject(p PeerConfirmInject) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	bc.peerConfirmInject = p
}

// NewBlockchain creates a new blockchain instance
func NewBlockchain() *Blockchain {
	return &Blockchain{
		transactions:    make(map[string]*Transaction),
		mempool:         make([]*Transaction, 0),
		pendingBlock:    make([]*Transaction, 0),
		addressTxs:      make(map[string][]*Transaction),
		blockHistory:    make([]BlockRecord, 0),
		confirmedHashes: make(map[string]bool),
		durableHead:     -1,
	}
}

// SetLedger attaches the Core ledger service (authoritative balances).
func (bc *Blockchain) SetLedger(ledger *core.LedgerService) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	bc.ledger = ledger
}

// SetDagCommitDigests caches network DAG commit order for the next L2 apply.
func (bc *Blockchain) SetDagCommitDigests(anchor string, digests []string) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	bc.dagCommitAnchor = anchor
	bc.dagCommitDigests = append([]string(nil), digests...)
}

// DagCommitDigests returns a copy of the cached commit digest order.
func (bc *Blockchain) DagCommitDigests() (anchor string, digests []string) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.dagCommitAnchor, append([]string(nil), bc.dagCommitDigests...)
}

// ClearDagCommitDigests clears the cached commit (e.g. after successful apply).
func (bc *Blockchain) ClearDagCommitDigests() {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	bc.dagCommitAnchor = ""
	bc.dagCommitDigests = nil
}

// Ledger returns the attached Core ledger service.
func (bc *Blockchain) Ledger() *core.LedgerService {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.ledger
}

// RocksStore returns the attached Core RocksDB client (nil if unavailable).
func (bc *Blockchain) RocksStore() *core.RocksStoreClient {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.rocks
}

// Init initializes the blockchain
func (bc *Blockchain) Init() error {
	// Initialize with default values
	// In production, this would connect to the actual platarium-network
	return nil
}

// GetBalance returns PLP balance from Core state (confirmed only).
func (bc *Blockchain) GetBalance(address string) (string, error) {
	bc.mu.RLock()
	ledger := bc.ledger
	bc.mu.RUnlock()
	if ledger == nil {
		return "", fmt.Errorf("core ledger unavailable")
	}
	q, err := ledger.Query(address)
	if err != nil {
		return "", err
	}
	return q.Balance, nil
}

// GetAccountQuery returns full Core account state for an address.
// Live ledger (state file) is authoritative for nonce/balance used by the next TX.
// RocksDB can lag when a commit fails or after faucet credits that only touch the ledger.
func (bc *Blockchain) GetAccountQuery(address string) (*core.AccountQuery, error) {
	bc.mu.RLock()
	ledger := bc.ledger
	bc.mu.RUnlock()
	if ledger != nil {
		if q, err := ledger.Query(address); err == nil {
			return q, nil
		}
	}
	if bc.RocksEnabled() {
		if q, err := bc.getAccountFromRocks(address); err == nil {
			return q, nil
		}
	}
	if ledger == nil {
		return nil, fmt.Errorf("core ledger unavailable")
	}
	return ledger.Query(address)
}

// GetTransaction returns a transaction by hash (RocksDB when available, else in-memory index).
// Rocks hits are cached into the explorer index so pagination does not re-fetch via CLI.
func (bc *Blockchain) GetTransaction(hash string) *Transaction {
	bc.mu.RLock()
	if tx := bc.transactions[hash]; tx != nil {
		bc.mu.RUnlock()
		return tx
	}
	bc.mu.RUnlock()
	if !bc.RocksEnabled() {
		return nil
	}
	tx := bc.getTransactionFromRocks(hash)
	if tx == nil {
		return nil
	}
	bc.mu.Lock()
	if existing := bc.transactions[hash]; existing != nil {
		bc.mu.Unlock()
		return existing
	}
	bc.transactions[hash] = tx
	bc.confirmedHashes[hash] = true
	if tx.From != "" {
		bc.addressTxs[tx.From] = append(bc.addressTxs[tx.From], tx)
	}
	if tx.To != "" && tx.To != tx.From {
		bc.addressTxs[tx.To] = append(bc.addressTxs[tx.To], tx)
	}
	bc.mu.Unlock()
	return tx
}

// ConfirmedTxRef is a lightweight pointer into the canonical block timeline.
type ConfirmedTxRef struct {
	Hash        string
	BlockNumber int64
	Timestamp   int64
}

// ConfirmedTxRefsNewestFirst lists every confirmed tx hash from in-memory blockHistory
// (newest block first). Prefer this over the explorer tx map when the index is still
// hydrating from RocksDB after restart.
func (bc *Blockchain) ConfirmedTxRefsNewestFirst() []ConfirmedTxRef {
	// Read Rocks head before the write lock. headBlockNumberFromRocks takes RLock.
	rocksHead, rocksOK := bc.headBlockNumberFromRocks()
	bc.mu.Lock()
	bc.attachConfirmedTxsToHistoryLocked()
	blocks := append([]BlockRecord(nil), bc.blockHistory...)
	extras := bc.indexTxsMissingFromHistoryLocked(blocks)
	bc.mu.Unlock()
	if len(blocks) == 0 && bc.RocksEnabled() {
		if fromRocks, err := bc.listBlockHistoryFromRocks(); err == nil && len(fromRocks) > 0 {
			blocks = fromRocks
			// Cache into memory so subsequent calls are cheap.
			bc.mu.Lock()
			if len(bc.blockHistory) == 0 {
				bc.blockHistory = append([]BlockRecord(nil), fromRocks...)
				if head := historyHead(fromRocks); head+1 > bc.blockCounter {
					bc.blockCounter = head + 1
				}
				bc.noteDurableHeadLocked()
			}
			bc.mu.Unlock()
		}
	}
	if len(blocks) == 0 && len(extras) == 0 {
		return nil
	}
	sort.Slice(blocks, func(i, j int) bool {
		return blocks[i].BlockNumber > blocks[j].BlockNumber
	})
	out := make([]ConfirmedTxRef, 0)
	seen := make(map[string]bool)
	for _, block := range blocks {
		// A block number the detail route will not serve must not appear in the list.
		// GetBlockByNumber hides anything above the Rocks head (#57).
		if rocksOK && block.BlockNumber > rocksHead {
			continue
		}
		for i := len(block.TxHashes) - 1; i >= 0; i-- {
			hash := block.TxHashes[i]
			if hash == "" || seen[hash] {
				continue
			}
			seen[hash] = true
			out = append(out, ConfirmedTxRef{
				Hash:        hash,
				BlockNumber: block.BlockNumber,
				Timestamp:   block.Timestamp,
			})
		}
	}
	var newestTs int64
	if len(out) > 0 {
		newestTs = out[0].Timestamp
	}
	front := make([]ConfirmedTxRef, 0)
	back := make([]ConfirmedTxRef, 0)
	for _, extra := range extras {
		if extra.Hash == "" || seen[extra.Hash] {
			continue
		}
		if rocksOK && extra.BlockNumber > rocksHead {
			continue
		}
		seen[extra.Hash] = true
		if extra.Timestamp >= newestTs {
			front = append(front, extra)
		} else {
			back = append(back, extra)
		}
	}
	sort.Slice(front, func(i, j int) bool {
		if front[i].Timestamp == front[j].Timestamp {
			return front[i].BlockNumber > front[j].BlockNumber
		}
		return front[i].Timestamp > front[j].Timestamp
	})
	out = append(front, out...)
	return append(out, back...)
}

// GetTransactionsByAddress returns transactions where address is sender or receiver
// (confirmed from RocksDB when available, plus mempool and pending block).
func (bc *Blockchain) GetTransactionsByAddress(address string) []*Transaction {
	seen := make(map[string]bool)
	out := make([]*Transaction, 0)

	appendMatch := func(tx *Transaction) {
		if tx == nil || tx.Hash == "" || seen[tx.Hash] {
			return
		}
		if tx.From != address && tx.To != address {
			return
		}
		seen[tx.Hash] = true
		out = append(out, tx)
	}

	if bc.RocksEnabled() {
		if rocks := bc.rocksClient(); rocks != nil {
			if hashes, err := rocks.RocksListAddressTxs(address); err == nil {
				for _, hash := range hashes {
					appendMatch(bc.getTransactionFromRocks(hash))
				}
			}
		}
	}

	bc.mu.RLock()
	defer bc.mu.RUnlock()

	for _, tx := range bc.addressTxs[address] {
		appendMatch(tx)
	}
	for _, tx := range bc.transactions {
		appendMatch(tx)
	}
	for _, tx := range bc.pendingBlock {
		appendMatch(tx)
	}
	for _, tx := range bc.mempool {
		appendMatch(tx)
	}

	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].Timestamp > out[i].Timestamp {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// AddTransaction adds a new transaction to the blockchain
func (bc *Blockchain) AddTransaction(tx *Transaction) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()

	if tx.Hash == "" {
		return errors.New("transaction hash is required")
	}

	bc.transactions[tx.Hash] = tx
	bc.lastTx = tx

	// Add to address transactions
	bc.addressTxs[tx.From] = append(bc.addressTxs[tx.From], tx)
	bc.addressTxs[tx.To] = append(bc.addressTxs[tx.To], tx)

	return nil
}

// GetLastTransaction returns the last added transaction
func (bc *Blockchain) GetLastTransaction() *Transaction {
	bc.mu.RLock()
	defer bc.mu.RUnlock()

	return bc.lastTx
}

// AddToMempool adds a transaction to the mempool (pending, not yet in chain)
func (bc *Blockchain) AddToMempool(tx *Transaction) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()

	if tx.Hash == "" {
		return errors.New("transaction hash is required")
	}
	// Never re-admit a tx already confirmed in a block. Late gossip (mempool:add
	// arriving after block_confirmed) otherwise makes confirmed txs reappear in
	// the mempool, which looks like txs "disappearing then coming back".
	if bc.confirmedHashes[tx.Hash] {
		return nil
	}
	for _, t := range bc.pendingBlock {
		if t == nil {
			continue
		}
		if t.Hash == tx.Hash {
			return nil
		}
		if t.From == tx.From && t.Nonce == tx.Nonce {
			return fmt.Errorf("nonce %d for %s is already in L1 pending", tx.Nonce, tx.From)
		}
	}
	for _, t := range bc.mempool {
		if t.Hash == tx.Hash {
			return nil
		}
		if t.From == tx.From && t.Nonce == tx.Nonce {
			return fmt.Errorf("nonce %d for %s is already in mempool", tx.Nonce, tx.From)
		}
	}
	bc.mempool = append(bc.mempool, tx)
	return nil
}

// HighestInFlightNonce returns the max nonce for address in mempool + L1 pending.
// ok=false when the sender has no in-flight txs.
func (bc *Blockchain) HighestInFlightNonce(address string) (int, bool) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	found := false
	maxN := 0
	consider := func(tx *Transaction) {
		if tx == nil || tx.From != address {
			return
		}
		if !found || tx.Nonce > maxN {
			maxN = tx.Nonce
			found = true
		}
	}
	for _, tx := range bc.mempool {
		consider(tx)
	}
	for _, tx := range bc.pendingBlock {
		consider(tx)
	}
	return maxN, found
}

// HasInFlightNonce reports whether mempool or L1 pending already holds this sender nonce.
func (bc *Blockchain) HasInFlightNonce(address string, nonce int) bool {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	for _, tx := range bc.mempool {
		if tx != nil && tx.From == address && tx.Nonce == nonce {
			return true
		}
	}
	for _, tx := range bc.pendingBlock {
		if tx != nil && tx.From == address && tx.Nonce == nonce {
			return true
		}
	}
	return false
}

// GetMempool returns a deterministically ordered copy of pending transactions.
// Order is stable (timestamp, then sender, then nonce) so repeated reads and
// reads across nodes never appear to "shuffle".
func (bc *Blockchain) GetMempool() []*Transaction {
	bc.mu.RLock()
	out := make([]*Transaction, len(bc.mempool))
	copy(out, bc.mempool)
	bc.mu.RUnlock()

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a == nil || b == nil {
			return a != nil
		}
		if a.Timestamp != b.Timestamp {
			return a.Timestamp < b.Timestamp
		}
		if a.From != b.From {
			return a.From < b.From
		}
		if a.Nonce != b.Nonce {
			return a.Nonce < b.Nonce
		}
		return a.Hash < b.Hash
	})
	return out
}

// RemoveFromMempool removes transactions by hash (after L1 collect sync from peer).
func (bc *Blockchain) RemoveFromMempool(hashes []string) {
	if len(hashes) == 0 {
		return
	}
	remove := make(map[string]bool, len(hashes))
	for _, h := range hashes {
		remove[h] = true
	}
	bc.mu.Lock()
	defer bc.mu.Unlock()
	next := make([]*Transaction, 0, len(bc.mempool))
	for _, tx := range bc.mempool {
		if tx == nil || !remove[tx.Hash] {
			next = append(next, tx)
			continue
		}
		if tx.Hash != "" && !bc.confirmedHashes[tx.Hash] {
			delete(bc.transactions, tx.Hash)
		}
	}
	bc.mempool = next
}

// SyncPendingBlock sets the pending block and removes those txs from mempool (multi-node L1 sync).
func (bc *Blockchain) SyncPendingBlock(txs []*Transaction) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	bc.pendingBlock = make([]*Transaction, 0, len(txs))
	hashes := make(map[string]bool, len(txs))
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		bc.pendingBlock = append(bc.pendingBlock, tx)
		hashes[tx.Hash] = true
	}
	if len(hashes) == 0 {
		return
	}
	nextMempool := make([]*Transaction, 0, len(bc.mempool))
	for _, tx := range bc.mempool {
		if tx == nil || !hashes[tx.Hash] {
			nextMempool = append(nextMempool, tx)
		}
	}
	bc.mempool = nextMempool
}

// GetMempoolTxsByHashes returns mempool transactions matching hashes in order; false if any hash missing.
func (bc *Blockchain) GetMempoolTxsByHashes(hashes []string) ([]*Transaction, bool) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	byHash := make(map[string]*Transaction, len(bc.mempool))
	for _, tx := range bc.mempool {
		if tx != nil && tx.Hash != "" {
			byHash[tx.Hash] = tx
		}
	}
	out := make([]*Transaction, 0, len(hashes))
	for _, hash := range hashes {
		tx, ok := byHash[hash]
		if !ok {
			return nil, false
		}
		out = append(out, tx)
	}
	return out, true
}

// PendingBlockMatchesHashes reports whether pending block has exactly the given hashes.
func (bc *Blockchain) PendingBlockMatchesHashes(hashes []string) bool {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	if len(hashes) != len(bc.pendingBlock) {
		return false
	}
	remaining := make(map[string]int, len(hashes))
	for _, h := range hashes {
		remaining[h]++
	}
	for _, tx := range bc.pendingBlock {
		if tx == nil {
			return false
		}
		remaining[tx.Hash]--
		if remaining[tx.Hash] < 0 {
			return false
		}
	}
	for _, count := range remaining {
		if count != 0 {
			return false
		}
	}
	return true
}

// L1CollectBlock moves all mempool TX into pending block (L1 collected, awaiting L2)
func (bc *Blockchain) L1CollectBlock() (moved []*Transaction) {
	return bc.L1CollectBlockLimit(0)
}

// L1CollectBlockLimit moves up to limit mempool txs into pending (limit <= 0 = all).
func (bc *Blockchain) L1CollectBlockLimit(limit int) (moved []*Transaction) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	n := len(bc.mempool)
	if limit > 0 && limit < n {
		n = limit
	}
	moved = make([]*Transaction, 0, n)
	bc.pendingBlock = make([]*Transaction, 0, n)
	for i := 0; i < n; i++ {
		tx := bc.mempool[i]
		bc.pendingBlock = append(bc.pendingBlock, tx)
		moved = append(moved, tx)
	}
	bc.mempool = bc.mempool[n:]
	return moved
}

// GetPendingBlock returns TX collected by L1 (block waiting for L2 confirm)
func (bc *Blockchain) GetPendingBlock() []*Transaction {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	out := make([]*Transaction, len(bc.pendingBlock))
	copy(out, bc.pendingBlock)
	return out
}

// SetPendingBlock replaces the pending block (used when syncing from L1 proposer so any node can run L2).
// Also removes those TX from mempool so they are not duplicated.
func (bc *Blockchain) SetPendingBlock(txs []*Transaction) {
	bc.SetPendingBlockAt(txs, 0)
}

// SetPendingBlockAt is SetPendingBlock plus the block timestamp the proposer validated with
// Core (block_cycle). L2 confirm applies the block with this timestamp as the deal clock.
func (bc *Blockchain) SetPendingBlockAt(txs []*Transaction, clockTS int64) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	bc.pendingClockTS = clockTS
	hashes := make(map[string]bool)
	bc.pendingBlock = make([]*Transaction, 0, len(txs))
	for _, tx := range txs {
		if tx != nil {
			bc.pendingBlock = append(bc.pendingBlock, tx)
			hashes[tx.Hash] = true
		}
	}
	// Remove same TX from mempool so we don't have duplicates
	newMempool := make([]*Transaction, 0, len(bc.mempool))
	for _, tx := range bc.mempool {
		if !hashes[tx.Hash] {
			newMempool = append(newMempool, tx)
		}
	}
	bc.mempool = newMempool
}

func parseFee(fee string) int64 {
	if fee == "" {
		return 0
	}
	n, _ := strconv.ParseInt(fee, 10, 64)
	if n < 0 {
		return 0
	}
	return n
}

// applyConfirmedTransactions applies each transaction through Core ledger.
// The state file is snapshotted first so a mid-batch failure can roll back cleanly.
// On success returns backupPath retained until DurableCommitAfterExplorer / DiscardStateBackup
// (never remove before Rocks/commit-marker success — #60/#78).
//
// clockTS is the block's consensus timestamp (unix seconds). Core uses it as the deal clock:
// deals past their deadline are closed before the block's txs run. 0 means no clock.
func (bc *Blockchain) applyConfirmedTransactions(txs []*Transaction, clockTS int64) (backupPath string, err error) {
	bc.mu.RLock()
	ledger := bc.ledger
	explorerOnly := bc.explorerOnlyConfirm
	bc.mu.RUnlock()
	if ledger == nil {
		if explorerOnly {
			// Peer unit tests: stage explorer views without Core apply (#61–#66).
			return "", nil
		}
		return "", fmt.Errorf("core ledger unavailable")
	}
	statePath := ledger.StateFilePath()
	backupPath = statePath + ".l2bak"
	if err := copyFile(statePath, backupPath); err != nil {
		return "", fmt.Errorf("snapshot state before L2 apply: %w", err)
	}

	rollback := func() {
		if err := copyFile(backupPath, statePath); err != nil {
			_ = err
		}
		os.Remove(backupPath)
	}

	txs, err = bc.maybeDagReorder(ledger, txs)
	if err != nil {
		rollback()
		return "", err
	}

	// Execution-first path (on by default): batch execute+commit.
	// Falls back to per-tx apply when any faucet credit is present or Core JSON missing,
	// or when PLATARIUM_KERNEL_EXEC=0.
	if core.KernelExecEnabled() {
		coreJSONs := make([]string, 0, len(txs))
		useKernel := true
		for _, tx := range txs {
			if tx == nil {
				continue
			}
			if tx.From == FaucetAddress {
				useKernel = false
				break
			}
			coreJSON, ok := ToCoreJSON(tx)
			if !ok {
				useKernel = false
				break
			}
			coreJSONs = append(coreJSONs, coreJSON)
		}
		if useKernel && len(coreJSONs) > 0 {
			if _, err := ledger.KernelApplyBatch(coreJSONs, clockTS); err != nil {
				rollback()
				return "", fmt.Errorf("kernel apply batch: %w", err)
			}
			return backupPath, nil
		}
	}

	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if tx.From == FaucetAddress {
			amt := parseAmount(tx)
			uplp := tx.FeeUplp
			if err := ledger.Credit(tx.To, amt, uplp); err != nil {
				rollback()
				return "", fmt.Errorf("faucet credit %s: %w", tx.Hash, err)
			}
			continue
		}
		coreJSON, ok := ToCoreJSON(tx)
		if !ok {
			rollback()
			return "", fmt.Errorf("transaction %s is not Core-compatible", tx.Hash)
		}
		if _, err := ledger.ApplyTx(coreJSON); err != nil {
			rollback()
			return "", fmt.Errorf("apply tx %s: %w", tx.Hash, err)
		}
	}
	return backupPath, nil
}

// maybeDagReorder reorders txs for L2 apply.
// Prefer cached DAG commit digests; fall back to local dag_order_digests.
func (bc *Blockchain) maybeDagReorder(ledger *core.LedgerService, txs []*Transaction) ([]*Transaction, error) {
	if !core.DagOrderingEnabled() || len(txs) < 2 {
		return txs, nil
	}
	for _, tx := range txs {
		if tx != nil && tx.From == FaucetAddress {
			return txs, nil
		}
	}
	digests := make([]string, 0, len(txs))
	for _, tx := range txs {
		if tx == nil || tx.Hash == "" {
			continue
		}
		digests = append(digests, tx.Hash)
	}
	if len(digests) < 2 {
		return txs, nil
	}

	if _, commitDigests := bc.DagCommitDigests(); len(commitDigests) > 0 {
		if overlap := core.DigestOverlapCount(commitDigests, digests); overlap > 0 {
			ordered := core.PermuteByDigests(commitDigests, txs, func(tx *Transaction) string {
				if tx == nil {
					return ""
				}
				return tx.Hash
			})
			bc.ClearDagCommitDigests()
			return ordered, nil
		}
	}

	producer := os.Getenv("PLATARIUM_NODE_ID")
	if producer == "" {
		producer = "n0"
	}
	ordered, err := ledger.DagOrderDigests(producer, digests)
	if err != nil {
		return nil, fmt.Errorf("dag order digests: %w", err)
	}
	if ordered == nil || !ordered.OK || len(ordered.Digests) == 0 {
		return txs, nil
	}
	return core.PermuteByDigests(ordered.Digests, txs, func(tx *Transaction) string {
		if tx == nil {
			return ""
		}
		return tx.Hash
	}), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

// AbandonPendingBlock clears the pending block. Hashes in drop are discarded;
// all other pending txs are returned to the mempool so the chain can progress.
func (bc *Blockchain) AbandonPendingBlock(drop []string) (returned, dropped int) {
	dropSet := make(map[string]bool, len(drop))
	for _, h := range drop {
		if h != "" {
			dropSet[h] = true
		}
	}
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if len(bc.pendingBlock) == 0 {
		return 0, 0
	}
	for _, tx := range bc.pendingBlock {
		if tx == nil || tx.Hash == "" {
			continue
		}
		if dropSet[tx.Hash] {
			dropped++
			// Purge unconfirmed index entries so explorer does not keep "ghost" txs.
			if !bc.confirmedHashes[tx.Hash] {
				delete(bc.transactions, tx.Hash)
			}
			continue
		}
		bc.mempool = append(bc.mempool, tx)
		returned++
	}
	bc.pendingBlock = bc.pendingBlock[:0]
	return returned, dropped
}

func (bc *Blockchain) L2ConfirmBlock() (moved []*Transaction, block BlockRecord, backupPath string, err error) {
	bc.mu.Lock()
	pendingCopy := make([]*Transaction, len(bc.pendingBlock))
	copy(pendingCopy, bc.pendingBlock)
	// Block time: the proposer's validated timestamp, else this node's clock now. Never a
	// tx field, which a sender controls.
	clockTS := bc.pendingClockTS
	if clockTS <= 0 {
		clockTS = time.Now().Unix()
	}
	pendingFinger := make([]string, 0, len(pendingCopy))
	for _, tx := range pendingCopy {
		if tx != nil {
			pendingFinger = append(pendingFinger, tx.Hash)
		}
	}
	bc.mu.Unlock()

	backupPath, applyErr := bc.applyConfirmedTransactions(pendingCopy, clockTS)
	if applyErr != nil {
		return nil, BlockRecord{}, "", applyErr
	}

	bc.mu.RLock()
	ledger := bc.ledger
	bc.mu.RUnlock()
	statePath := ""
	if ledger != nil {
		statePath = ledger.StateFilePath()
	}

	bc.mu.Lock()
	defer bc.mu.Unlock()
	// H9: abort if pending set changed while we applied the copy.
	if len(bc.pendingBlock) != len(pendingCopy) {
		if statePath != "" && backupPath != "" {
			_ = copyFile(backupPath, statePath)
		}
		os.Remove(backupPath)
		bc.pendingBlock = bc.pendingBlock[:0]
		return nil, BlockRecord{}, "", fmt.Errorf("%w: pending changed during apply", ErrL2ConfirmTOCTOU)
	}
	for i, tx := range bc.pendingBlock {
		h := ""
		if tx != nil {
			h = tx.Hash
		}
		if i >= len(pendingFinger) || h != pendingFinger[i] {
			if statePath != "" && backupPath != "" {
				_ = copyFile(backupPath, statePath)
			}
			os.Remove(backupPath)
			bc.pendingBlock = bc.pendingBlock[:0]
			return nil, BlockRecord{}, "", fmt.Errorf("%w: pending hash mismatch at %d", ErrL2ConfirmTOCTOU, i)
		}
	}
	// Keep backupPath until Rocks commit succeeds (H10 / R2-H2).
	block = BlockRecord{
		BlockNumber: bc.blockCounter,
		Timestamp:   0,
		TxHashes:    make([]string, 0),
		TxCount:     0,
		TotalFees:   0,
	}
	bc.blockCounter++
	moved = make([]*Transaction, 0, len(pendingCopy))
	for _, tx := range pendingCopy {
		fee := parseFee(tx.Fee)
		if fee == 0 && tx.FeeUplp > 0 {
			fee = int64(tx.FeeUplp)
		}
		block.TotalFees += fee
		bc.totalFeesCollected += fee
		tx.BlockNumber = block.BlockNumber
		bc.transactions[tx.Hash] = tx
		bc.lastTx = tx
		bc.addressTxs[tx.From] = append(bc.addressTxs[tx.From], tx)
		bc.addressTxs[tx.To] = append(bc.addressTxs[tx.To], tx)
		block.TxHashes = append(block.TxHashes, tx.Hash)
		block.TxCount++
		bc.confirmedHashes[tx.Hash] = true
		if block.Timestamp == 0 || tx.Timestamp > 0 {
			block.Timestamp = tx.Timestamp
		}
		moved = append(moved, tx)
	}
	bc.pendingBlock = bc.pendingBlock[:0]
	bc.pendingClockTS = 0
	// The header and every peer use this timestamp, so it must be the one Core ran with.
	block.Timestamp = clockTS
	if block.Timestamp == 0 {
		if bc.lastTx != nil {
			block.Timestamp = bc.lastTx.Timestamp
		} else {
			block.Timestamp = time.Now().Unix()
		}
	}
	bc.blockHistory = append(bc.blockHistory, block)
	if err := bc.persistChain(); err != nil {
		// Roll Core back and undo explorer mutations (#28) — do not leave tip applied.
		// Keep backup until explorer rollback succeeds.
		if statePath != "" && backupPath != "" {
			_ = copyFile(backupPath, statePath)
		}
		bc.undoExplorerConfirmLocked(block, moved, "pending")
		if backupPath != "" {
			_ = os.Remove(backupPath)
		}
		return nil, BlockRecord{}, "", fmt.Errorf("%w: %v", ErrExplorerPersistAfterApply, err)
	}
	return moved, block, backupPath, nil
}

// DiscardStateBackup removes a Core state snapshot after Rocks commit succeeds.
func DiscardStateBackup(backupPath string) {
	if backupPath != "" {
		_ = os.Remove(backupPath)
	}
}

// ConfirmExplorerWithoutCore applies in-memory explorer confirm + persistChain without Core apply.
// requeueOnFail is "pending" (L2) or "mempool" (legacy). On persist failure, restores Core from
// backupPath→statePath (when set), undoes explorer, then removes backup. Used by unit tests for #28.
func (bc *Blockchain) ConfirmExplorerWithoutCore(txs []*Transaction, requeueOnFail, backupPath, statePath string) (moved []*Transaction, block BlockRecord, err error) {
	bc.mu.Lock()
	defer bc.mu.Unlock()

	block = BlockRecord{
		BlockNumber: bc.blockCounter,
		Timestamp:   0,
		TxHashes:    make([]string, 0),
		TxCount:     0,
		TotalFees:   0,
	}
	bc.blockCounter++
	moved = make([]*Transaction, 0, len(txs))
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		fee := parseFee(tx.Fee)
		if fee == 0 && tx.FeeUplp > 0 {
			fee = int64(tx.FeeUplp)
		}
		block.TotalFees += fee
		bc.totalFeesCollected += fee
		tx.BlockNumber = block.BlockNumber
		bc.transactions[tx.Hash] = tx
		bc.lastTx = tx
		bc.addressTxs[tx.From] = append(bc.addressTxs[tx.From], tx)
		bc.addressTxs[tx.To] = append(bc.addressTxs[tx.To], tx)
		block.TxHashes = append(block.TxHashes, tx.Hash)
		block.TxCount++
		bc.confirmedHashes[tx.Hash] = true
		if block.Timestamp == 0 || tx.Timestamp > 0 {
			block.Timestamp = tx.Timestamp
		}
		moved = append(moved, tx)
	}
	if block.Timestamp == 0 {
		block.Timestamp = time.Now().Unix()
	}
	bc.blockHistory = append(bc.blockHistory, block)
	if err := bc.persistChain(); err != nil {
		if statePath != "" && backupPath != "" {
			_ = copyFile(backupPath, statePath)
		}
		bc.undoExplorerConfirmLocked(block, moved, requeueOnFail)
		if backupPath != "" {
			_ = os.Remove(backupPath)
		}
		return nil, BlockRecord{}, fmt.Errorf("%w: %v", ErrExplorerPersistAfterApply, err)
	}
	return moved, block, nil
}

func removeTxFromAddressIndex(list []*Transaction, hash string) []*Transaction {
	if len(list) == 0 || hash == "" {
		return list
	}
	out := list[:0]
	for _, tx := range list {
		if tx == nil || tx.Hash == hash {
			continue
		}
		out = append(out, tx)
	}
	return out
}

// undoExplorerConfirmLocked reverses in-memory confirm side effects. Caller holds bc.mu.
// requeue is "pending" (L2) or "mempool" (legacy confirm).
func (bc *Blockchain) undoExplorerConfirmLocked(block BlockRecord, moved []*Transaction, requeue string) {
	if n := len(bc.blockHistory); n > 0 && bc.blockHistory[n-1].BlockNumber == block.BlockNumber {
		bc.blockHistory = bc.blockHistory[:n-1]
		if bc.blockCounter == block.BlockNumber+1 {
			bc.blockCounter = block.BlockNumber
		}
	}
	bc.totalFeesCollected -= block.TotalFees
	if bc.totalFeesCollected < 0 {
		bc.totalFeesCollected = 0
	}
	for _, tx := range moved {
		if tx == nil {
			continue
		}
		delete(bc.transactions, tx.Hash)
		delete(bc.confirmedHashes, tx.Hash)
		if bc.lastTx != nil && bc.lastTx.Hash == tx.Hash {
			bc.lastTx = nil
		}
		if tx.From != "" {
			bc.addressTxs[tx.From] = removeTxFromAddressIndex(bc.addressTxs[tx.From], tx.Hash)
		}
		if tx.To != "" {
			bc.addressTxs[tx.To] = removeTxFromAddressIndex(bc.addressTxs[tx.To], tx.Hash)
		}
		tx.BlockNumber = 0
		switch requeue {
		case "mempool":
			bc.mempool = append(bc.mempool, tx)
		default:
			bc.pendingBlock = append(bc.pendingBlock, tx)
		}
	}
}

// rollbackConfirmLocked restores Core from backupPath and undoes explorer tip side effects.
// Shared by UndoLastConfirmedBlock (L2/legacy) and peer AddConfirmedBlock (#60/#78).
// Caller must hold bc.mu. Does not re-persist chain.json — caller decides.
// Returns an error only when Core restore from backup fails; explorer undo still runs.
func (bc *Blockchain) rollbackConfirmLocked(block BlockRecord, moved []*Transaction, backupPath, requeue string) error {
	var restoreErr error
	if bc.ledger != nil && backupPath != "" {
		if err := copyFile(backupPath, bc.ledger.StateFilePath()); err != nil {
			restoreErr = fmt.Errorf("restore core state after rocks failure: %w", err)
		}
	}
	bc.undoExplorerConfirmLocked(block, moved, requeue)
	if backupPath != "" {
		_ = os.Remove(backupPath)
	}
	return restoreErr
}

// UndoLastConfirmedBlock restores Core from backupPath, removes the tip explorer block,
// and requeues moved txs into pending (H10 / R2-H2 compensating action).
// Uses the same rollbackConfirmLocked primitive as peer AddConfirmedBlock (#78).
func (bc *Blockchain) UndoLastConfirmedBlock(block BlockRecord, moved []*Transaction, backupPath string) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if err := bc.rollbackConfirmLocked(block, moved, backupPath, "pending"); err != nil {
		return err
	}
	return bc.persistChain()
}

// ConfirmMempoolToChain moves all mempool transactions into the chain (legacy: one step).
// Returns Core state backupPath that must be discarded after Rocks succeeds or used for Undo.
func (bc *Blockchain) ConfirmMempoolToChain() (moved []*Transaction, block BlockRecord, backupPath string, err error) {
	bc.mu.Lock()
	mempoolCopy := make([]*Transaction, len(bc.mempool))
	copy(mempoolCopy, bc.mempool)
	bc.mu.Unlock()

	clockTS := time.Now().Unix()
	backupPath, err = bc.applyConfirmedTransactions(mempoolCopy, clockTS)
	if err != nil {
		return nil, BlockRecord{}, "", err
	}

	bc.mu.Lock()
	defer bc.mu.Unlock()
	block = BlockRecord{
		BlockNumber: bc.blockCounter,
		Timestamp:   0,
		TxHashes:    make([]string, 0),
		TxCount:     0,
		TotalFees:   0,
	}
	bc.blockCounter++
	moved = make([]*Transaction, 0, len(bc.mempool))
	for _, tx := range bc.mempool {
		fee := parseFee(tx.Fee)
		block.TotalFees += fee
		bc.totalFeesCollected += fee
		tx.BlockNumber = block.BlockNumber
		bc.transactions[tx.Hash] = tx
		bc.lastTx = tx
		bc.addressTxs[tx.From] = append(bc.addressTxs[tx.From], tx)
		bc.addressTxs[tx.To] = append(bc.addressTxs[tx.To], tx)
		block.TxHashes = append(block.TxHashes, tx.Hash)
		block.TxCount++
		if block.Timestamp == 0 || tx.Timestamp > 0 {
			block.Timestamp = tx.Timestamp
		}
		moved = append(moved, tx)
	}
	bc.mempool = bc.mempool[:0]
	block.Timestamp = clockTS
	if block.Timestamp == 0 {
		if bc.lastTx != nil {
			block.Timestamp = bc.lastTx.Timestamp
		} else {
			block.Timestamp = time.Now().Unix()
		}
	}
	bc.blockHistory = append(bc.blockHistory, block)
	if err := bc.persistChain(); err != nil {
		// Keep backup until explorer rollback succeeds (#28).
		if bc.ledger != nil && backupPath != "" {
			_ = copyFile(backupPath, bc.ledger.StateFilePath())
		}
		bc.undoExplorerConfirmLocked(block, moved, "mempool")
		if backupPath != "" {
			_ = os.Remove(backupPath)
		}
		return nil, BlockRecord{}, "", fmt.Errorf("%w: %v", ErrExplorerPersistAfterApply, err)
	}
	return moved, block, backupPath, nil
}

// AddConfirmedBlock adds a block received from a peer. Returns false if the block is already known.
// On same-height different hash: prefer stronger vote score; automatic reorg is not supported (P0 detect).
// backupPath is retained until DurableCommitAfterExplorer succeeds (shared confirm primitive #60);
// callers must not DiscardStateBackup before Rocks/commit marker success.
func (bc *Blockchain) AddConfirmedBlock(block BlockRecord, txs []*Transaction) (added bool, backupPath string, err error) {
	bc.mu.Lock()
	for _, b := range bc.blockHistory {
		if b.BlockNumber != block.BlockNumber {
			continue
		}
		if b.BlockHash != "" && block.BlockHash != "" && b.BlockHash == block.BlockHash {
			bc.mu.Unlock()
			return false, "", nil
		}
		if b.BlockHash == block.BlockHash && block.BlockHash == "" {
			bc.mu.Unlock()
			return false, "", nil
		}
		// Competing block at same height
		if PreferBlock(b, block) {
			bc.mu.Unlock()
			return false, "", fmt.Errorf("%w at height %d: peer block preferred (L2Yes=%d hash=%s) but reorg unsupported; local keeps %s",
				ErrForkConflict, block.BlockNumber, block.L2Yes, shortHash(block.BlockHash), shortHash(b.BlockHash))
		}
		bc.mu.Unlock()
		return false, "", fmt.Errorf("%w at height %d: keeping local block (L2Yes=%d hash=%s) over peer (L2Yes=%d hash=%s)",
			ErrForkConflict, block.BlockNumber, b.L2Yes, shortHash(b.BlockHash), block.L2Yes, shortHash(block.BlockHash))
	}
	bc.mu.Unlock()

	backupPath, err = bc.applyConfirmedTransactions(txs, block.Timestamp)
	if err != nil {
		return false, "", err
	}

	bc.mu.Lock()
	defer bc.mu.Unlock()

	if block.BlockNumber >= 0 && block.BlockNumber+1 > bc.blockCounter {
		bc.blockCounter = block.BlockNumber + 1
	}

	txHashes := make(map[string]bool)
	moved := make([]*Transaction, 0, len(txs))
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		fee := parseFee(tx.Fee)
		if fee == 0 && tx.FeeUplp > 0 {
			fee = int64(tx.FeeUplp)
		}
		tx.BlockNumber = block.BlockNumber
		bc.transactions[tx.Hash] = tx
		bc.lastTx = tx
		bc.addressTxs[tx.From] = append(bc.addressTxs[tx.From], tx)
		bc.addressTxs[tx.To] = append(bc.addressTxs[tx.To], tx)
		txHashes[tx.Hash] = true
		bc.confirmedHashes[tx.Hash] = true
		bc.totalFeesCollected += fee
		moved = append(moved, tx)
	}
	for _, h := range block.TxHashes {
		if h != "" {
			bc.confirmedHashes[h] = true
		}
	}
	newMempool := make([]*Transaction, 0, len(bc.mempool))
	for _, tx := range bc.mempool {
		if !txHashes[tx.Hash] {
			newMempool = append(newMempool, tx)
		}
	}
	bc.mempool = newMempool
	newPending := make([]*Transaction, 0, len(bc.pendingBlock))
	for _, tx := range bc.pendingBlock {
		if !txHashes[tx.Hash] {
			newPending = append(newPending, tx)
		}
	}
	bc.pendingBlock = newPending

	bc.blockHistory = append(bc.blockHistory, block)

	// Injected explorer write failure (#61/#79): shared undo; never leave a half tip.
	if bc.peerConfirmInject == PeerInjectExplorerWrite {
		_ = bc.rollbackConfirmLocked(block, moved, backupPath, "mempool")
		return false, "", fmt.Errorf("%w: explorer write failed: injected failure (no half tip)", ErrExplorerPersistAfterApply)
	}

	if err := bc.persistChain(); err != nil {
		// Shared UndoLastConfirmedBlock primitive (rollbackConfirmLocked) — no half tip (#60/#78).
		_ = bc.rollbackConfirmLocked(block, moved, backupPath, "mempool")
		return false, "", fmt.Errorf("%w: %v", ErrExplorerPersistAfterApply, err)
	}
	// Backup retained for DurableCommitAfterExplorer / FinalizeConfirmedBlock durability half.
	return true, backupPath, nil
}

func shortHash(h string) string {
	if len(h) <= 12 {
		return h
	}
	return h[:12]
}

// GetAllTransactions returns a stable snapshot of the in-memory transaction index.
//
// Do not rebuild this list from RocksDB here. The Rocks adapter invokes the Core
// CLI once per block and once per transaction; transient failures during that
// multi-call scan previously produced successful but incomplete explorer
// responses. The in-memory index is updated on admission/confirmation, restored
// from chain storage at startup, and is also the source of ChainTxCount.
func (bc *Blockchain) GetAllTransactions() []*Transaction {
	bc.mu.RLock()
	defer bc.mu.RUnlock()

	out := make([]*Transaction, 0, len(bc.transactions))
	for _, tx := range bc.transactions {
		out = append(out, tx)
	}
	sortTxsByTimestamp(out)
	return out
}

func sortTxsByTimestamp(txs []*Transaction) {
	for i := 0; i < len(txs); i++ {
		for j := i + 1; j < len(txs); j++ {
			if txs[j].Timestamp < txs[i].Timestamp {
				txs[i], txs[j] = txs[j], txs[i]
			}
		}
	}
}

// TxHashToBlockNumber maps confirmed transaction hashes to their block numbers.
// Uses in-memory blockHistory first (synced from Rocks at startup) to avoid a full
// Rocks CLI scan on every explorer request.
func (bc *Blockchain) TxHashToBlockNumber() map[string]int64 {
	bc.mu.RLock()
	out := make(map[string]int64)
	for _, block := range bc.blockHistory {
		for _, hash := range block.TxHashes {
			if hash != "" {
				out[hash] = block.BlockNumber
			}
		}
	}
	bc.mu.RUnlock()
	if len(out) > 0 {
		return out
	}
	if bc.RocksEnabled() {
		if blocks, err := bc.listBlockHistoryFromRocks(); err == nil {
			for _, block := range blocks {
				for _, hash := range block.TxHashes {
					if hash != "" {
						out[hash] = block.BlockNumber
					}
				}
			}
		}
	}
	return out
}

// SetBlockVoteCounts sets L1/L2 vote counts, duration and miners for a block (for analytics; call after L2 confirm).
func (bc *Blockchain) SetBlockVoteCounts(blockNumber int64, l1Yes, l1No, l2Yes, l2No, durationMs int, l1BeneficiaryNodeId, l2ConfirmerNodeId string) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	for i := range bc.blockHistory {
		if bc.blockHistory[i].BlockNumber == blockNumber {
			bc.blockHistory[i].L1Yes = l1Yes
			bc.blockHistory[i].L1No = l1No
			bc.blockHistory[i].L2Yes = l2Yes
			bc.blockHistory[i].L2No = l2No
			bc.blockHistory[i].DurationMs = durationMs
			bc.blockHistory[i].L1BeneficiaryNodeId = l1BeneficiaryNodeId
			bc.blockHistory[i].L2ConfirmerNodeId = l2ConfirmerNodeId
			return
		}
	}
}

// SetBlockVoteDetails stores per-node L1/L2 votes for a block (consensus log).
func (bc *Blockchain) SetBlockVoteDetails(blockNumber int64, l1Votes, l2Votes map[string]bool) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	for i := range bc.blockHistory {
		if bc.blockHistory[i].BlockNumber == blockNumber {
			if len(l1Votes) > 0 {
				bc.blockHistory[i].L1Votes = make(map[string]bool, len(l1Votes))
				for k, v := range l1Votes {
					bc.blockHistory[i].L1Votes[k] = v
				}
			}
			if len(l2Votes) > 0 {
				bc.blockHistory[i].L2Votes = make(map[string]bool, len(l2Votes))
				for k, v := range l2Votes {
					bc.blockHistory[i].L2Votes[k] = v
				}
			}
			return
		}
	}
}

// parseAmount returns amount in μPLP from tx Value or AmountUplp.
func parseAmount(tx *Transaction) uint64 {
	if tx.AmountUplp > 0 {
		return tx.AmountUplp
	}
	if tx.Value != "" {
		if n, err := strconv.ParseUint(tx.Value, 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// FaucetAddress is the sender address for faucet transactions.
const FaucetAddress = "faucet"

// MelancholyFaucetAmountPLP is the default testnet faucet drip (whole PLP units).
const MelancholyFaucetAmountPLP = 5000

// MicroPLPPerPLP: on-chain PLP asset balances and tx amounts use μPLP (minimal units).
const MicroPLPPerPLP = uint64(1_000_000)

// InstantFaucetCredit applies testnet PLP directly via Core state-credit (no consensus).
// plp is whole PLP; Core balance is credited in μPLP (plp * 1e6).
func (bc *Blockchain) InstantFaucetCredit(to string, plp uint64) (*Transaction, error) {
	if plp == 0 {
		return nil, fmt.Errorf("faucet amount must be positive")
	}
	if plp > ^uint64(0)/MicroPLPPerPLP {
		return nil, fmt.Errorf("faucet amount too large")
	}
	amountUplp := plp * MicroPLPPerPLP
	bc.mu.RLock()
	ledger := bc.ledger
	bc.mu.RUnlock()
	if ledger == nil {
		return nil, fmt.Errorf("core ledger unavailable")
	}
	// Credit PLP asset balance in minimal units (μPLP); fee μPLP wallet stays untouched.
	if err := ledger.Credit(to, amountUplp, 0); err != nil {
		return nil, err
	}
	tx := &Transaction{
		Hash:       fmt.Sprintf("faucet-%d-%s", time.Now().UnixNano(), to),
		From:       FaucetAddress,
		To:         to,
		Value:      strconv.FormatUint(amountUplp, 10),
		Fee:        "0",
		Nonce:      0,
		Timestamp:  time.Now().Unix(),
		Type:       "faucet",
		AssetType:  "native",
		AmountUplp: amountUplp,
		FeeUplp:    0,
	}
	if err := bc.AddTransaction(tx); err != nil {
		return tx, err
	}
	bc.mu.Lock()
	persistErr := bc.persistChain()
	bc.mu.Unlock()
	if persistErr != nil {
		return tx, persistErr
	}
	return tx, nil
}

const genesisPreviousHash = "0000000000000000000000000000000000000000000000000000000000000000"

// GetPreviousBlockHash returns the hash of the latest block that already has a BlockHash.
// Important: L2ConfirmBlock appends the new block before assemble/ApplyBlockHeader, so the
// tip may temporarily have an empty hash — skip those or every block would link to genesis.
func (bc *Blockchain) GetPreviousBlockHash() string {
	bc.mu.RLock()
	for i := len(bc.blockHistory) - 1; i >= 0; i-- {
		if h := bc.blockHistory[i].BlockHash; h != "" {
			bc.mu.RUnlock()
			return h
		}
	}
	bc.mu.RUnlock()

	if rocksHead, ok := bc.headBlockNumberFromRocks(); ok && rocksHead >= 0 {
		// Prefer the latest rocks block that already has a hash (usually the tip).
		if b := bc.getBlockFromRocks(rocksHead); b != nil && b.BlockHash != "" {
			return b.BlockHash
		}
		if rocksHead > 0 {
			if b := bc.getBlockFromRocks(rocksHead - 1); b != nil && b.BlockHash != "" {
				return b.BlockHash
			}
		}
	}
	return genesisPreviousHash
}

// PreviousHashForBlock returns the parent hash that blockNumber should reference.
func (bc *Blockchain) PreviousHashForBlock(blockNumber int64) string {
	if blockNumber <= 0 {
		return genesisPreviousHash
	}
	parent := blockNumber - 1
	bc.mu.RLock()
	for i := range bc.blockHistory {
		if bc.blockHistory[i].BlockNumber == parent && bc.blockHistory[i].BlockHash != "" {
			h := bc.blockHistory[i].BlockHash
			bc.mu.RUnlock()
			return h
		}
	}
	bc.mu.RUnlock()
	if b := bc.getBlockFromRocks(parent); b != nil && b.BlockHash != "" {
		return b.BlockHash
	}
	return genesisPreviousHash
}

// NextBlockNumber returns the block number for the next confirmed block.
func (bc *Blockchain) NextBlockNumber() int64 {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.blockCounter
}

// ApplyBlockHeader sets Core-assembled header fields on the last block in history
// and persists the explorer chain cache (chain.json) so restarts keep hashes + txs.
func (bc *Blockchain) ApplyBlockHeader(blockNumber int64, header core.BlockHeader, producerNodeID string) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	for i := range bc.blockHistory {
		if bc.blockHistory[i].BlockNumber == blockNumber {
			bc.blockHistory[i].BlockHash = header.BlockHash
			bc.blockHistory[i].MerkleRoot = header.MerkleRoot
			bc.blockHistory[i].StateRoot = header.StateRoot
			bc.blockHistory[i].PreviousHash = header.PreviousHash
			if producerNodeID != "" {
				bc.blockHistory[i].ProducerNodeID = producerNodeID
			}
			if err := bc.persistChain(); err != nil {
				// Non-fatal for consensus; RocksDB remains canonical when enabled.
				_ = err
			}
			return
		}
	}
}

// ListRecentBlocks returns the newest blocks without walking the whole chain.
// Page is 1-based. An in-memory history is used when it is already loaded.
// Otherwise only the requested slice is read from Rocks, starting at the tip.
func (bc *Blockchain) ListRecentBlocks(limit, page int) []BlockRecord {
	if limit <= 0 {
		limit = DefaultBlockPageLimit
	}
	if limit > 200 {
		limit = 200
	}
	if page < 1 {
		page = 1
	}
	bc.mu.RLock()
	mem := append([]BlockRecord(nil), bc.blockHistory...)
	bc.mu.RUnlock()
	if len(mem) > 0 {
		if rocksHead, ok := bc.headBlockNumberFromRocks(); ok {
			mem = FreezeBlockHistory(mem, rocksHead, true)
		}
		return PageBlocks(mem, BlockPageQuery{Limit: limit, Page: page})
	}
	if !bc.RocksEnabled() {
		return []BlockRecord{}
	}
	head, ok := bc.headBlockNumberFromRocks()
	if !ok || head < 1 {
		return []BlockRecord{}
	}
	need := page * limit
	collected := make([]BlockRecord, 0, need)
	for n := head; n >= 1 && len(collected) < need; n-- {
		if block := bc.getBlockFromRocks(n); block != nil {
			collected = append(collected, *block)
		}
	}
	start := (page - 1) * limit
	if start >= len(collected) {
		return []BlockRecord{}
	}
	end := start + limit
	if end > len(collected) {
		end = len(collected)
	}
	return collected[start:end]
}

// GetBlockHistory returns block records for analytics (with L1/L2 votes when available).
// When Rocks is SoT, blocks ahead of Rocks head are frozen out of the served tip (#57).
func (bc *Blockchain) GetBlockHistory() []BlockRecord {
	bc.mu.RLock()
	var out []BlockRecord
	if len(bc.blockHistory) > 0 {
		out = make([]BlockRecord, len(bc.blockHistory))
		copy(out, bc.blockHistory)
	}
	bc.mu.RUnlock()
	if len(out) == 0 && bc.RocksEnabled() {
		if blocks, err := bc.listBlockHistoryFromRocks(); err == nil {
			out = blocks
		}
	}
	if rocksHead, ok := bc.headBlockNumberFromRocks(); ok {
		return FreezeBlockHistory(out, rocksHead, true)
	}
	return out
}

// GetBlockByNumber returns a copy of the block record for the given block number, or nil if not found.
// When Rocks is SoT, blocks ahead of Rocks head are not served as canonical (#57).
func (bc *Blockchain) GetBlockByNumber(blockNumber int64) *BlockRecord {
	if rocksHead, ok := bc.headBlockNumberFromRocks(); ok {
		if blockNumber > rocksHead {
			return nil
		}
	}
	bc.mu.RLock()
	for i := range bc.blockHistory {
		if bc.blockHistory[i].BlockNumber == blockNumber {
			b := bc.blockHistory[i]
			out := new(BlockRecord)
			*out = b
			if len(b.TxHashes) > 0 {
				out.TxHashes = make([]string, len(b.TxHashes))
				copy(out.TxHashes, b.TxHashes)
			}
			bc.mu.RUnlock()
			return out
		}
	}
	bc.mu.RUnlock()
	if bc.RocksEnabled() {
		return bc.getBlockFromRocks(blockNumber)
	}
	return nil
}

// ChainStats holds aggregate stats for analytics
type ChainStats struct {
	ChainTxCount int   `json:"chainTxCount"`
	MempoolCount int   `json:"mempoolCount"`
	PendingCount int   `json:"pendingCount"`
	TotalFees    int64 `json:"totalFees"`
	LastBlockNum int64 `json:"lastBlockNumber"`
}

// GetStats returns current chain/mempool/pending stats and total fees
func (bc *Blockchain) GetStats() ChainStats {
	bc.mu.RLock()
	chainTxCount := len(bc.transactions)
	mempoolCount := len(bc.mempool)
	pendingCount := len(bc.pendingBlock)
	totalFees := bc.totalFeesCollected
	if bc.rocks != nil && bc.rocks.Enabled() {
		canonical := make(map[string]bool)
		for _, block := range bc.blockHistory {
			for _, hash := range block.TxHashes {
				if hash != "" {
					canonical[hash] = true
				}
			}
		}
		chainTxCount = len(canonical)
	}
	bc.mu.RUnlock()

	lastNum := bc.HeadBlockNumber()
	if lastNum < 0 {
		lastNum = 0
	}
	st := ChainStats{
		ChainTxCount: chainTxCount,
		MempoolCount: mempoolCount,
		PendingCount: pendingCount,
		TotalFees:    totalFees,
		LastBlockNum: lastNum,
	}
	return st
}
