package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"platarium-gateway-go/internal/blockchain"
	"platarium-gateway-go/internal/core"
	"platarium-gateway-go/internal/handlers"
	"platarium-gateway-go/internal/logger"
	"platarium-gateway-go/internal/network"
	"platarium-gateway-go/internal/nodes"
	"platarium-gateway-go/internal/websocket"

	"github.com/gorilla/mux"
)

var (
	portREST  = flag.Int("port", 1812, "REST API port")
	portWS    = flag.Int("ws", 1813, "WebSocket server port")
	testnet   = flag.Bool("testnet", false, "Test network mode: requires Platarium Core (platarium-cli) for transaction validation; rejects TX without valid signature")
	stateFile = flag.String("state-file", "", "Core state file path (default: PLATARIUM_STATE_FILE env or data/core-state.json)")
	chainFile = flag.String("chain-file", "", "Chain persistence file (default: derived from state file or PLATARIUM_CHAIN_FILE)")
	tlsCert   = flag.String("tls-cert", "", "TLS certificate file for REST (or PLATARIUM_TLS_CERT)")
	tlsKey    = flag.String("tls-key", "", "TLS private key file for REST (or PLATARIUM_TLS_KEY)")
	wsTLSCert = flag.String("ws-tls-cert", "", "TLS cert for WebSocket (defaults to --tls-cert)")
	wsTLSKey  = flag.String("ws-tls-key", "", "TLS key for WebSocket (defaults to --tls-key)")
	peerTLSCA = flag.String("peer-tls-ca", "", "CA bundle for wss peer connections (PLATARIUM_PEER_TLS_CA)")
	doctor    = flag.Bool("doctor", false, "Read-only consistency diagnostic (state_file/Rocks/chain.json) then exit; does not repair")
)

// requireConsensusAuth gates L1/L2 confirm routes (H11).
// Token: PLATARIUM_CONSENSUS_TOKEN, else PLATARIUM_CORE_RPC_TOKEN.
// Header: Authorization: Bearer <token> or X-Platarium-Consensus-Token.
// Empty token + PLATARIUM_CONSENSUS_INSECURE=1 allows (local only).
func requireConsensusAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		expected := strings.TrimSpace(os.Getenv("PLATARIUM_CONSENSUS_TOKEN"))
		if expected == "" {
			expected = strings.TrimSpace(os.Getenv("PLATARIUM_CORE_RPC_TOKEN"))
		}
		insecure := strings.EqualFold(strings.TrimSpace(os.Getenv("PLATARIUM_CONSENSUS_INSECURE")), "1") ||
			strings.EqualFold(strings.TrimSpace(os.Getenv("PLATARIUM_CONSENSUS_INSECURE")), "true")
		if expected == "" {
			// R2-H3: --testnet must not open L1/L2. Opt in only with PLATARIUM_CONSENSUS_INSECURE=1.
			if insecure {
				next(w, r)
				return
			}
			http.Error(w, "consensus auth required: set PLATARIUM_CONSENSUS_TOKEN", http.StatusUnauthorized)
			return
		}
		got := strings.TrimSpace(r.Header.Get("X-Platarium-Consensus-Token"))
		if got == "" {
			auth := r.Header.Get("Authorization")
			if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
				got = strings.TrimSpace(auth[7:])
			}
		}
		if got != expected {
			http.Error(w, "unauthorized consensus route", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func getLocalIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "localhost"
	}

	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil {
				return ipnet.IP.String()
			}
		}
	}
	return "localhost"
}

func main() {
	flag.Parse()

	if *stateFile != "" {
		os.Setenv("PLATARIUM_STATE_FILE", *stateFile)
	}
	if *chainFile != "" {
		os.Setenv("PLATARIUM_CHAIN_FILE", *chainFile)
	}

	if *chainFile != "" {
		os.Setenv("PLATARIUM_CHAIN_FILE", *chainFile)
	}

	restCert := *tlsCert
	restKey := *tlsKey
	if restCert == "" {
		restCert = os.Getenv("PLATARIUM_TLS_CERT")
	}
	if restKey == "" {
		restKey = os.Getenv("PLATARIUM_TLS_KEY")
	}
	wsCert := *wsTLSCert
	wsKey := *wsTLSKey
	if wsCert == "" {
		wsCert = restCert
	}
	if wsKey == "" {
		wsKey = restKey
	}
	peerCA := *peerTLSCA
	if peerCA == "" {
		peerCA = os.Getenv("PLATARIUM_PEER_TLS_CA")
	}

	log.Println("[Logging activated]")
	if *testnet {
		log.Println("[TESTNET] Test network mode: Core validation required for transactions")
		_ = os.Setenv("PLATARIUM_CORE_TESTNET", "1")
		// Local demo wallet/sign over RPC (H7) — never enable on mainnet by default.
		_ = os.Setenv("PLATARIUM_CORE_ALLOW_REMOTE_SIGN", "1")
		_ = os.Setenv("PLATARIUM_DAG_ALLOW_UNSIGNED", "1")
	}
	core.EnsureCoreRPCAuthEnv()
	log.Printf("Starting Platarium Gateway v1.1.0.16 on REST:%d, WS:%d", *portREST, *portWS)

	// Initialize blockchain
	bc := blockchain.NewBlockchain()
	if err := bc.Init(); err != nil {
		log.Fatalf("Failed to initialize blockchain: %v", err)
	}
	log.Println("Blockchain initialized for REST API")

	// Get node host
	nodeHost := os.Getenv("NODE_HOST")
	if nodeHost == "" {
		nodeHost = getLocalIP()
	}

	// Initialize nodes manager
	nodesManager := nodes.NewNodesManager(*portWS, nodeHost)
	wsScheme := "ws"
	if network.TLSEnabled(wsCert, wsKey) {
		wsScheme = "wss"
	}
	nodesManager.SetNodeAddress(fmt.Sprintf("%s://%s:%d", wsScheme, nodeHost, *portWS))
	nodesManager.SetRestBaseURL("http://" + nodeHost + ":" + strconv.Itoa(*portREST))
	if network.TLSEnabled(restCert, restKey) {
		nodesManager.SetRestBaseURL("https://" + nodeHost + ":" + strconv.Itoa(*portREST))
	}
	if peerCA != "" {
		if peerTLS, err := network.LoadPeerTLS(peerCA); err != nil {
			log.Fatalf("Failed to load peer TLS CA: %v", err)
		} else {
			nodesManager.SetPeerTLSConfig(peerTLS)
		}
	}
	logger.SetNodeID(nodesManager.GetNodeID())
	log.Printf("[NODE] Initialized node: %s at ws://%s:%d", nodesManager.GetNodeID(), nodeHost, *portWS)

	// Initialize WebSocket server
	wsServer := websocket.NewServer(*portWS, bc, nodesManager)
	if network.TLSEnabled(wsCert, wsKey) {
		wsServer.SetTLS(wsCert, wsKey)
	}

	// Setup REST API
	router := mux.NewRouter()
	// CORS must wrap the whole router (not router.Use): gorilla/mux runs Use() middleware
	// only when a route matches - OPTIONS preflight to POST-only routes would 404 without CORS.
	router.Use(loggingMiddleware)

	// Initialize handlers (testnet mode requires Core for TX validation)
	handler, err := handlers.NewHandler(bc, nodesManager, wsServer, *testnet)
	if err != nil {
		log.Fatalf("Failed to create handler: %v", err)
	}
	if *doctor {
		// Diagnostic only — never repairs ledgers (issue #67).
		rep := handler.RunDoctorConsistency()
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		if rep.Status == blockchain.ConsistencyStatusDiverged {
			os.Exit(2)
		}
		os.Exit(0)
	}
	if handlers.AutoBlockEnabled(*testnet) {
		handler.StartAutoBlockWorker()
		log.Printf("[AUTO-BLOCK] Gas-triggered block worker enabled (testnet consensus)")
	}

	// Static file server for web UI
	router.PathPrefix("/web/").Handler(http.StripPrefix("/web/", http.FileServer(http.Dir("./web/"))))

	// API Routes (must be registered before root handler)
	router.HandleFunc("/api", handler.HealthCheck).Methods("GET")
	router.HandleFunc("/network", handler.NetworkStatus).Methods("GET")
	router.HandleFunc("/sockets", handler.GetSockets).Methods("GET")
	// Read-only consistency diagnostic (issue #67) — never mutates / repairs ledgers.
	router.HandleFunc("/internal/consistency", handler.ConsistencyCheck).Methods("GET")
	// Minimal durability counters (issue #69) — see metrics.HowToRead.
	router.HandleFunc("/internal/counters", handler.DurabilityCountersCheck).Methods("GET")

	// RPC endpoints for monitoring (must be registered before root handler)
	router.HandleFunc("/rpc/status", handler.GetDetailedStatus).Methods("GET")
	router.HandleFunc("/rpc/sockets", handler.GetSockets).Methods("GET")
	router.HandleFunc("/rpc/ping", handler.PingPeer).Methods("GET")
	router.HandleFunc("/rpc/v1", handler.ChainRPC).Methods("POST")

	// Blockchain API routes
	router.HandleFunc("/pg-bal/{address}", handler.GetBalance).Methods("GET")
	router.HandleFunc("/pg-tx/{hash}", handler.GetTransaction).Methods("GET")
	router.HandleFunc("/pg-alltx/{address}", handler.GetTransactions).Methods("GET")
	router.HandleFunc("/pg-sendtx", handler.SendTransaction).Methods("POST")
	router.HandleFunc("/api/nonce/allocate", handler.AllocateNonce).Methods("POST")
	router.HandleFunc("/api/nonce/release", handler.ReleaseNonce).Methods("POST")
	// Demo UI: mempool, list all TX, demo send (mempool only), confirm block
	router.HandleFunc("/api/mempool", handler.GetMempool).Methods("GET")
	router.HandleFunc("/api/transactions", handler.GetAllTransactions).Methods("GET")
	router.HandleFunc("/api/blocks", handler.GetBlockHistory).Methods("GET")
	router.HandleFunc("/api/block/{blockNumber}", handler.GetBlock).Methods("GET")
	router.HandleFunc("/api/stats", handler.GetStats).Methods("GET")
	router.HandleFunc("/api/accounts", handler.GetAccounts).Methods("GET")
	router.HandleFunc("/api/demo-sendtx", handler.DemoSendTx).Methods("POST")
	router.HandleFunc("/api/pending-block", handler.GetPendingBlock).Methods("GET")
	router.HandleFunc("/api/l1-collect", requireConsensusAuth(handler.L1CollectBlock)).Methods("POST")
	router.HandleFunc("/api/l2-confirm", requireConsensusAuth(handler.L2ConfirmBlock)).Methods("POST")
	router.HandleFunc("/api/confirm-block", requireConsensusAuth(handler.ConfirmBlock)).Methods("POST")
	router.HandleFunc("/api/reward-config", handler.GetRewardConfig).Methods("GET")
	router.HandleFunc("/api/fee-distribution", handler.GetFeeDistribution).Methods("GET")
	router.HandleFunc("/api/node-ratings", handler.GetNodeRatings).Methods("GET")
	router.HandleFunc("/api/last-votes", handler.GetLastVotes).Methods("GET")
	// Lab mutation routes (test-set-load, reward-credit-l1): ENABLE_LAB_ENDPOINTS only.
	handlers.RegisterLabRoutes(router, handler)
	router.HandleFunc("/api/generate-wallet", handler.GenerateWallet).Methods("GET")
	router.HandleFunc("/api/restore-wallet", handler.RestoreWallet).Methods("POST")
	router.HandleFunc("/api/faucet", handler.Faucet).Methods("POST")
	router.HandleFunc("/api/faucet/cooldown", handler.FaucetCooldown).Methods("GET")
	router.HandleFunc("/api/turn-ice", handler.WebRtcTurnIce).Methods("GET")
	router.HandleFunc("/api/e2ee-pubkey", handler.GetE2eePubkey).Methods("GET")
	router.HandleFunc("/api/channel-identity", handler.GetChannelIdentity).Methods("GET")
	router.HandleFunc("/api/channel-identity", handler.PutChannelIdentity).Methods("POST")

	// First-contact messaging economy (protocol contacts on Gateway; PLP escrow on Core)
	router.HandleFunc("/api/contact/pricing", handler.GetContactPricing).Methods("GET")
	router.HandleFunc("/api/contact/pricing", handler.SetContactPricing).Methods("POST")
	router.HandleFunc("/api/contact/protocol", handler.QueryProtocolContact).Methods("GET")
	router.HandleFunc("/api/contact/request", handler.CreateContactRequest).Methods("POST")
	router.HandleFunc("/api/contact/respond", handler.RespondContactRequest).Methods("POST")
	router.HandleFunc("/api/contact/requests", handler.ListContactRequests).Methods("GET")
	router.HandleFunc("/api/contact/request/{id}", handler.GetContactRequestStatus).Methods("GET")
	// Escrow API — status query + settle ack + real lock/settle submit (Core-signed)
	router.HandleFunc("/api/deals/lock", handler.SubmitDealLock).Methods("POST")
	router.HandleFunc("/api/deals/settle", handler.SubmitDealSettle).Methods("POST")
	router.HandleFunc("/api/deals/dispute-settle", handler.SubmitDealDisputeSettle).Methods("POST")
	router.HandleFunc("/api/deals", handler.ListDeals).Methods("GET")
	router.HandleFunc("/api/deals/dispute", handler.OpenDealDispute).Methods("POST")
	router.HandleFunc("/api/deals/volunteers", handler.PutVolunteerRoster).Methods("PUT")
	router.HandleFunc("/api/deals/volunteers/briefs", handler.ListVolunteerBriefs).Methods("GET")
	router.HandleFunc("/api/deals/volunteers/height", handler.FreezeVolunteerHeight).Methods("POST")
	router.HandleFunc("/api/deals/cases/{caseId}", handler.GetVolunteerBrief).Methods("GET")
	router.HandleFunc("/api/deals/cases/{caseId}/commit", handler.CommitVolunteer).Methods("POST")
	router.HandleFunc("/api/deals/cases/{caseId}/reveal", handler.RevealVolunteer).Methods("POST")
	router.HandleFunc("/api/deals/assigned", handler.ListAssignedDeals).Methods("GET")
	router.HandleFunc("/api/deals/{id}/panel", handler.GetDealPanel).Methods("GET")
	router.HandleFunc("/api/deals/{id}/votes", handler.SubmitDealVote).Methods("POST")
	router.HandleFunc("/api/deals/{id}/votes", handler.ListDealVotes).Methods("GET")
	router.HandleFunc("/api/deals/{id}", handler.GetDeal).Methods("GET")
	router.HandleFunc("/api/volunteers/roster", handler.ListBondedVolunteers).Methods("GET")
	router.HandleFunc("/api/volunteers/lock", handler.SubmitVolunteerBond).Methods("POST")
	router.HandleFunc("/api/volunteers/unbond", handler.SubmitVolunteerUnbond).Methods("POST")
	router.HandleFunc("/api/volunteers/bond", handler.BondVolunteer).Methods("POST")
	router.HandleFunc("/api/reports", handler.OpenMessengerReport).Methods("POST")
	router.HandleFunc("/api/reports", handler.ListMessengerReports).Methods("GET")
	router.HandleFunc("/api/reports/limited", handler.MessengerReportLimited).Methods("GET")
	router.HandleFunc("/api/reports/cases/{caseId}", handler.GetMessengerReport).Methods("GET")
	router.HandleFunc("/api/reports/cases/{caseId}/commit", handler.CommitMessengerReport).Methods("POST")
	router.HandleFunc("/api/reports/cases/{caseId}/reveal", handler.RevealMessengerReport).Methods("POST")
	router.HandleFunc("/api/reports/cases/{caseId}/rewards", handler.MessengerReportRewards).Methods("GET")
	router.HandleFunc("/api/messenger/blocks", handler.ListBlocks).Methods("GET")
	router.HandleFunc("/api/messenger/blocks", handler.BlockAddress).Methods("POST")
	router.HandleFunc("/api/messenger/blocks", handler.UnblockAddress).Methods("DELETE")
	router.HandleFunc("/api/messenger/blocks/unblock", handler.UnblockAddress).Methods("POST")
	router.HandleFunc("/api/escrow/lock", handler.SubmitEscrowLock).Methods("POST")
	router.HandleFunc("/api/escrow/settle", handler.SubmitEscrowSettle).Methods("POST")
	router.HandleFunc("/api/escrow/settled", handler.AckEscrowSettled).Methods("POST")
	router.HandleFunc("/api/escrow/{id}", handler.GetEscrowStatus).Methods("GET")

	// Desk ML proxy (Phase 3 / Sprint 1)
	router.HandleFunc("/api/ai/chat/completions", handler.AiChatCompletions).Methods("POST")
	router.HandleFunc("/api/ai/quota", handler.AiQuota).Methods("GET")
	router.HandleFunc("/api/ai/models", handler.AiModels).Methods("GET")

	// Serve index.html at root and /index.html (must be last to not interfere with other routes)
	router.HandleFunc("/index.html", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "./web/index.html")
	}).Methods("GET")

	router.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Only serve index.html for exact root path
		if r.URL.Path == "/" {
			http.ServeFile(w, r, "./web/index.html")
		} else {
			// For any other path, return 404
			http.NotFound(w, r)
		}
	}).Methods("GET")

	// Start REST API server
	restServer := &http.Server{
		Addr:    fmt.Sprintf("0.0.0.0:%d", *portREST), // Listen on all interfaces
		Handler: corsMiddleware(router),
	}

	go func() {
		if network.TLSEnabled(restCert, restKey) {
			log.Printf("[REST] REST API running with TLS on 0.0.0.0:%d", *portREST)
			if err := restServer.ListenAndServeTLS(restCert, restKey); err != nil && err != http.ErrServerClosed {
				log.Fatalf("REST API server error: %v", err)
			}
			return
		}
		log.Printf("[REST] REST API running on 0.0.0.0:%d (all interfaces)", *portREST)
		if err := restServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("REST API server error: %v", err)
		}
	}()

	// Start WebSocket server
	go func() {
		if err := wsServer.Start(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("WebSocket server error: %v", err)
		}
	}()

	// Connect to peer nodes after a delay (for 100-node testnet use PLATARIUM_PEER_CONNECT_DELAY_SEC=8)
	peerDelaySec := 1
	if s := os.Getenv("PLATARIUM_PEER_CONNECT_DELAY_SEC"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			if n > 60 {
				n = 60
			}
			peerDelaySec = n
		}
	}
	peerDelay := time.Duration(peerDelaySec) * time.Second
	go func() {
		time.Sleep(peerDelay)
		log.Println("[NODE] Connecting to peer nodes...")
		nodesManager.ConnectToPeers()
	}()

	// Wait for interrupt signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down servers...")
	wsServer.Stop()
	restServer.Close()
	handler.Close()
	log.Println("Servers stopped")
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Platarium-Wallet")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("[HTTP] %s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}
