package websocket

// Realtime WebSocket gateway for PlatariumGateway (current release: v1.1.0.16).

import (
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"platarium-gateway-go/internal/blockchain"
	"platarium-gateway-go/internal/blocks"
	"platarium-gateway-go/internal/contacteconomy"
	"platarium-gateway-go/internal/nodes"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	// Larger buffers help when relaying E2EE media (video notes up to ~8 MiB plaintext).
	ReadBufferSize:  64 * 1024,
	WriteBufferSize: 64 * 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true // Allow all origins
	},
}

// Max inbound WebSocket frame for client + peer sockets.
// Must cover base64 E2EE media (~8 MiB plaintext ≈ 11 MiB text) plus JSON envelope.
const wsMaxMessageBytes = 16 * 1024 * 1024

// Max length of message "text" field (E2EE ciphertext / base64 wire).
const maxDirectMessageTextBytes = 12 * 1024 * 1024

// Server represents the WebSocket server
type Server struct {
	port            int
	blockchain      *blockchain.Blockchain
	nodesManager    *nodes.NodesManager
	tlsCertFile     string
	tlsKeyFile      string
	clients         map[string]*Client            // by client ID (socket)
	clientsByAddr   map[string]map[string]*Client // wallet address → clientID → client (multi-device)
	offlineMessages map[string][]OfflineMessage   // buffered messages for offline addresses
	// Last known X25519 public keys (base64) for messenger E2EE; kept after disconnect until overwritten.
	e2eePubKeys    map[string]string
	mu             sync.RWMutex
	server         *http.Server
	messageHandler func(map[string]interface{}) // Handler for incoming peer messages
	contactEconomy *contacteconomy.Store
	blockBook      *blocks.Book
	// proveOwnership verifies wallet control for sensitive WS protocol actions.
	proveOwnership func(address, signature, mnemonic, alphanumeric, pubMain string) error
	// Sliding window of group_protocol sends (sender → unix timestamps).
	groupProtocolHits map[string][]int64
}

// Client represents a WebSocket client connection
type Client struct {
	ID            string
	Conn          *websocket.Conn
	IPAddress     string
	ConnectedAt   time.Time
	Address       string // Wallet address (claimed and/or authenticated)
	Authenticated bool   // true only after register ownership proof succeeded
	DeviceID      string // Stable per-browser device id (from client)
	DeviceLabel   string // User-visible label (e.g. "MacBook")
	mu            sync.Mutex
}

// AuthenticatedOwner returns the bound address only when the session proved ownership.
// Claimed-only Address is not treated as proof.
func (c *Client) AuthenticatedOwner() string {
	if c == nil || !c.Authenticated {
		return ""
	}
	return c.Address
}

// tryWriteJSON writes JSON when Conn is set; no-op for nil Conn (unit tests).
func (c *Client) tryWriteJSON(v interface{}) {
	if c == nil || c.Conn == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.Conn.WriteJSON(v)
}

// OfflineMessage represents a message stored while recipient is offline
type OfflineMessage struct {
	From       string
	To         string
	Text       string
	Timestamp  int64 // sender-side logical time
	BufferedAt int64 // gateway wall time when queued; used for 24h retention
}

// NewServer creates a new WebSocket server
func NewServer(port int, bc *blockchain.Blockchain, nm *nodes.NodesManager) *Server {
	s := &Server{
		port:              port,
		blockchain:        bc,
		nodesManager:      nm,
		clients:           make(map[string]*Client),
		clientsByAddr:     make(map[string]map[string]*Client),
		offlineMessages:   make(map[string][]OfflineMessage),
		e2eePubKeys:       make(map[string]string),
		groupProtocolHits: make(map[string][]int64),
	}

	// Set local sockets getter
	nm.SetLocalSocketsGetter(s.GetConnectedSockets)

	// Set message handler for peer messages
	nm.SetWSMessageHandler(s.HandleIncomingPeerMessage)

	return s
}

// SetContactEconomy attaches first-contact protocol state (optional).
func (s *Server) SetContactEconomy(store *contacteconomy.Store) {
	s.mu.Lock()
	s.contactEconomy = store
	s.mu.Unlock()
}

// SetBlocks attaches the personal block list used to refuse a sender's own messages.
func (s *Server) SetBlocks(book *blocks.Book) {
	s.mu.Lock()
	s.blockBook = book
	s.mu.Unlock()
}

// SetOwnershipProver attaches a Gateway ownership check for WS pricing / protocol writes.
func (s *Server) SetOwnershipProver(fn func(address, signature, mnemonic, alphanumeric, pubMain string) error) {
	s.mu.Lock()
	s.proveOwnership = fn
	s.mu.Unlock()
}

// SetTLS enables HTTPS/WSS for the WebSocket server when cert and key paths are set.
func (s *Server) SetTLS(certFile, keyFile string) {
	s.tlsCertFile = certFile
	s.tlsKeyFile = keyFile
}

// Start starts the WebSocket server
func (s *Server) Start() error {
	go s.runOfflineMessageJanitor()

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleWebSocket)

	s.server = &http.Server{
		Addr:    fmt.Sprintf("0.0.0.0:%d", s.port), // Listen on all interfaces
		Handler: mux,
	}

	log.Printf("[WS] WebSocket server listening on 0.0.0.0:%d (all interfaces)", s.port)
	if s.tlsCertFile != "" && s.tlsKeyFile != "" {
		return s.server.ListenAndServeTLS(s.tlsCertFile, s.tlsKeyFile)
	}
	return s.server.ListenAndServe()
}

// Stop stops the WebSocket server
func (s *Server) Stop() {
	if s.server != nil {
		s.server.Close()
	}
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket upgrade error: %v", err)
		return
	}
	conn.SetReadLimit(wsMaxMessageBytes)

	// Detect peer connection
	isPeer := r.URL.Query().Get("peer") == "1"
	if isPeer && s.nodesManager != nil {
		peerAddr := conn.RemoteAddr().String()
		log.Printf("[NODE] Incoming peer connection from %s", peerAddr)
		s.nodesManager.HandleIncomingPeer(conn, peerAddr)
		return
	}

	clientID := uuid.New().String()
	clientIP := r.RemoteAddr
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
		clientIP = forwarded
	}

	client := &Client{
		ID:          clientID,
		Conn:        conn,
		IPAddress:   clientIP,
		ConnectedAt: time.Now(),
		Address:     "", // Will be set when client registers their address
	}

	s.mu.Lock()
	s.clients[clientID] = client
	s.mu.Unlock()

	log.Printf("[SOCKET] Client connected: %s (IP: %s)", clientID, clientIP)

	// Announce client connection to peer nodes
	if s.nodesManager != nil {
		connectedAt := client.ConnectedAt.Format(time.RFC3339)
		s.nodesManager.AnnounceClientConnected(clientID, clientIP, connectedAt)
	}

	// Handle client messages (also handles peer messages)
	go s.handleClientMessages(client)

	// Cleanup on disconnect
	defer func() {
		s.mu.Lock()
		client, exists := s.clients[clientID]
		if exists {
			delete(s.clients, clientID)
			if client.Address != "" {
				s.removeClientFromAddrLocked(client.Address, clientID)
			}
		}
		addr := ""
		if exists {
			addr = client.Address
		}
		s.mu.Unlock()

		log.Printf("[SOCKET] Client disconnected: %s", clientID)

		if addr != "" {
			s.broadcastDevicesUpdate(addr)
		}

		if s.nodesManager != nil {
			s.nodesManager.AnnounceClientDisconnected(clientID)
		}
	}()
}

func (s *Server) handlePeerMessages(conn *websocket.Conn, clientID string) {
	for {
		var msg map[string]interface{}
		if err := conn.ReadJSON(&msg); err != nil {
			break
		}

		msgType, _ := msg["type"].(string)
		data, _ := msg["data"].(map[string]interface{})

		switch msgType {
		case "node:announce":
			// This is handled by nodes manager
		case "sockets:request":
			s.handleSocketsRequest(conn)
		case "sockets:response":
			if s.nodesManager != nil {
				s.nodesManager.HandleSocketsResponse(data)
			}
		case "blockchain:event":
			// Handle blockchain events from peers
			eventType, _ := data["eventType"].(string)
			eventData, _ := data["data"].(map[string]interface{})
			s.BroadcastToClients(eventType, eventData)
		}
	}
}

func (s *Server) handleClientMessages(client *Client) {
	// Keep connection alive by reading messages.
	// IMPORTANT: on read error treat the connection as broken and exit the loop
	// to avoid panic "repeated read on failed websocket connection".
	for {
		var msg map[string]interface{}
		if err := client.Conn.ReadJSON(&msg); err != nil {
			log.Printf("[SOCKET] Error reading from client %s: %v", client.ID, err)
			// On any error close the socket and exit the loop.
			// Gorilla WebSocket does not allow safe continued reads after a fatal error.
			_ = client.Conn.Close()
			break
		}

		msgType, _ := msg["type"].(string)
		data, _ := msg["data"].(map[string]interface{})

		switch msgType {
		case "newTransaction":
			s.handleNewTransaction(data)
		case "ping":
			// Respond to ping
			client.Conn.WriteJSON(map[string]interface{}{
				"type": "pong",
			})
		case "register":
			// Client registers their wallet address
			s.handleClientRegister(client, data)
		case "message":
			// Direct message between clients
			s.handleDirectMessage(client, data)
		case "devices:list":
			s.handleDevicesList(client)
		case "devices:logout":
			s.handleDevicesLogout(client, data)
		case "e2eePubKeyRequest":
			s.handleE2eePubKeyRequest(client, data)
		case "protocolContactQuery":
			s.handleProtocolContactQuery(client, data)
		case "contactRequest":
			s.handleContactRequestWS(client, data)
		case "contactRespond":
			s.handleContactRespondWS(client, data)
		case "contactPricingAnnounce":
			s.handleContactPricingAnnounce(client, data)
		case "testSetLoad", "test-set-load", "rewardCreditL1", "reward-credit-l1":
			// Lab mutations are REST-only (RegisterLabRoutes); reject WS aliases.
			client.tryWriteJSON(map[string]interface{}{
				"type": "error",
				"data": map[string]interface{}{"error": "lab mutations not available over websocket"},
			})
		}
	}
}

// knownWSClientMessageTypes lists inbound client message types handled by handleClientMessages.
// Lab mutation names are intentionally absent from productive handlers (rejected above).
func knownWSClientMessageTypes() []string {
	return []string{
		"newTransaction",
		"ping",
		"register",
		"message",
		"devices:list",
		"devices:logout",
		"e2eePubKeyRequest",
		"protocolContactQuery",
		"contactRequest",
		"contactRespond",
		"contactPricingAnnounce",
	}
}

// wsLabMutationAliasAttempts are historical/guessed aliases audited for TASK-014 / issue #43.
func wsLabMutationAliasAttempts() []string {
	return []string{"testSetLoad", "test-set-load", "rewardCreditL1", "reward-credit-l1"}
}

func (s *Server) handleNewTransaction(data map[string]interface{}) {
	from, _ := data["from"].(string)
	to, _ := data["to"].(string)
	amount, _ := data["amount"].(string)

	log.Printf("Processing transaction: from %s to %s amount %s", from, to, amount)

	// Create transaction
	tx := &blockchain.Transaction{
		Hash:      uuid.New().String(),
		From:      from,
		To:        to,
		Value:     amount,
		Fee:       "1",
		Timestamp: time.Now().Unix(),
		Type:      "transfer",
		AssetType: "native",
	}

	// Add to blockchain
	if err := s.blockchain.AddTransaction(tx); err != nil {
		s.BroadcastToClients("transactionError", map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	log.Printf("Transaction added with hash: %s, Fee: %s coreon", tx.Hash, tx.Fee)

	eventData := map[string]interface{}{
		"hash":  tx.Hash,
		"from":  tx.From,
		"to":    tx.To,
		"value": tx.Value,
	}

	// Broadcast to local clients
	s.BroadcastToClients("transactionProcessed", eventData)

	// Broadcast to peer nodes
	if s.nodesManager != nil {
		s.nodesManager.BroadcastBlockchainEvent("transactionProcessed", eventData, "")
	}
}

func (s *Server) handleSocketsRequest(conn *websocket.Conn) {
	sockets := s.GetConnectedSockets()
	conn.WriteJSON(map[string]interface{}{
		"type": "sockets:response",
		"data": map[string]interface{}{
			"nodeId":  s.nodesManager.GetNodeID(),
			"sockets": sockets,
		},
	})
}

// BroadcastToClients broadcasts an event to all connected clients
func (s *Server) BroadcastToClients(eventType string, data map[string]interface{}) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	message := map[string]interface{}{
		"type": eventType,
		"data": data,
	}

	for _, client := range s.clients {
		client.mu.Lock()
		if err := client.Conn.WriteJSON(message); err != nil {
			log.Printf("Error broadcasting to client %s: %v", client.ID, err)
		}
		client.mu.Unlock()
	}
}

// BroadcastEvent broadcasts an event (alias for BroadcastToClients)
func (s *Server) BroadcastEvent(eventType string, data map[string]interface{}) {
	s.BroadcastToClients(eventType, data)
}

// GetConnectedSockets returns all connected client sockets
func (s *Server) GetConnectedSockets() []*nodes.SocketInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sockets := make([]*nodes.SocketInfo, 0, len(s.clients))
	for _, client := range s.clients {
		sockets = append(sockets, &nodes.SocketInfo{
			SocketID:    client.ID,
			IPAddress:   client.IPAddress,
			ConnectedAt: client.ConnectedAt.Format(time.RFC3339),
			NodeID:      s.nodesManager.GetNodeID(),
		})
	}
	return sockets
}

const (
	offlineMessageTTLSeconds      = 86400 // 24h retention on gateway
	offlineMessageMaxPerRecipient = 500
	offlineMessageJanitorInterval = 30 * time.Minute
)

func (s *Server) runOfflineMessageJanitor() {
	ticker := time.NewTicker(offlineMessageJanitorInterval)
	defer ticker.Stop()
	for range ticker.C {
		s.pruneExpiredOfflineMessages()
	}
}

func (s *Server) pruneExpiredOfflineMessages() {
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	for to, buf := range s.offlineMessages {
		kept := buf[:0]
		for _, m := range buf {
			ba := m.BufferedAt
			if ba == 0 {
				ba = m.Timestamp
			}
			if now-ba <= offlineMessageTTLSeconds {
				kept = append(kept, m)
			}
		}
		if len(kept) == 0 {
			delete(s.offlineMessages, to)
		} else {
			s.offlineMessages[to] = kept
		}
	}
}

func offlineMessageAgeOK(m OfflineMessage, now int64) bool {
	ba := m.BufferedAt
	if ba == 0 {
		ba = m.Timestamp
	}
	return now-ba <= offlineMessageTTLSeconds
}
