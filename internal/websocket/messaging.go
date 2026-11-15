package websocket

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"platarium-gateway-go/internal/contacteconomy"
	"platarium-gateway-go/internal/protocol"
)

// --- multi-device helpers (callers must hold s.mu when using *Locked variants) ---

func (s *Server) removeClientFromAddrLocked(address, clientID string) {
	m := s.clientsByAddr[address]
	if m == nil {
		return
	}
	delete(m, clientID)
	if len(m) == 0 {
		delete(s.clientsByAddr, address)
	}
}

func (s *Server) addClientToAddrLocked(address string, client *Client) {
	m := s.clientsByAddr[address]
	if m == nil {
		m = make(map[string]*Client)
		s.clientsByAddr[address] = m
	}
	// Same deviceId reconnecting: drop previous socket for that device.
	// Clear Address + Authenticated so the replaced session cannot keep ownership.
	if client.DeviceID != "" {
		for id, c := range m {
			if c != nil && c.DeviceID == client.DeviceID && c.ID != client.ID {
				c.Address = ""
				c.Authenticated = false
				delete(m, id)
				go func(old *Client) {
					old.tryWriteJSON(map[string]interface{}{
						"type": "forceLogout",
						"data": map[string]interface{}{
							"reason": "device_replaced",
						},
					})
					if old.Conn != nil {
						_ = old.Conn.Close()
					}
				}(c)
			}
		}
	}
	m[client.ID] = client
}

func (s *Server) snapshotClientsForAddr(address string) []*Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotClientsForAddrLocked(address)
}

func (s *Server) snapshotClientsForAddrLocked(address string) []*Client {
	m := s.clientsByAddr[address]
	if len(m) == 0 {
		return nil
	}
	out := make([]*Client, 0, len(m))
	for _, c := range m {
		if c != nil {
			out = append(out, c)
		}
	}
	return out
}

func (s *Server) deviceEntriesForAddrLocked(address string) []map[string]interface{} {
	m := s.clientsByAddr[address]
	out := make([]map[string]interface{}, 0, len(m))
	for _, c := range m {
		if c == nil {
			continue
		}
		out = append(out, map[string]interface{}{
			"deviceId":    c.DeviceID,
			"deviceLabel": c.DeviceLabel,
			"clientId":    c.ID,
			"connectedAt": c.ConnectedAt.Unix(),
		})
	}
	return out
}

func (s *Server) fanOutJSON(address string, payload map[string]interface{}) (okCount int) {
	recipients := s.snapshotClientsForAddr(address)
	var dead []*Client
	for _, c := range recipients {
		c.mu.Lock()
		err := c.Conn.WriteJSON(payload)
		c.mu.Unlock()
		if err != nil {
			dead = append(dead, c)
			continue
		}
		okCount++
	}
	if len(dead) > 0 {
		s.mu.Lock()
		for _, c := range dead {
			if c.Address != "" {
				s.removeClientFromAddrLocked(c.Address, c.ID)
			}
			delete(s.clients, c.ID)
		}
		s.mu.Unlock()
	}
	return okCount
}

func (s *Server) broadcastDevicesUpdate(address string) {
	if address == "" {
		return
	}
	s.mu.RLock()
	devices := s.deviceEntriesForAddrLocked(address)
	recipients := s.snapshotClientsForAddrLocked(address)
	s.mu.RUnlock()
	payload := map[string]interface{}{
		"type": "devices:update",
		"data": map[string]interface{}{
			"address":     address,
			"deviceCount": len(devices),
			"devices":     devices,
		},
	}
	for _, c := range recipients {
		c.tryWriteJSON(payload)
	}
}

// handleClientRegister handles client address registration (multi-device safe).
// Address may be claimed without proof for routing; ownership session (Authenticated)
// requires mnemonic+alphanumeric or sig-core via the Gateway ownership prover.
func (s *Server) handleClientRegister(client *Client, data map[string]interface{}) {
	if _, err := s.bindClientRegister(client, data); err != nil {
		log.Printf("[MESSAGE] Register failed for client %s: %v", client.ID, err)
		client.tryWriteJSON(map[string]interface{}{
			"type": "registerError",
			"data": map[string]interface{}{"error": err.Error()},
		})
	}
}

// bindClientRegister applies register/bind state. Ownership (Authenticated) is set only when
// resolveRegisterAuthentication succeeds with proof; reconnect without proof stays unauthenticated.
// Returns registered payload data for tests; nil Conn is allowed (no WS writes).
func (s *Server) bindClientRegister(client *Client, data map[string]interface{}) (map[string]interface{}, error) {
	addressRaw, ok := data["address"].(string)
	if !ok || addressRaw == "" {
		return nil, fmt.Errorf("address required")
	}
	address := normalizePlatariumAddress(addressRaw)

	deviceID, _ := data["deviceId"].(string)
	deviceLabel, _ := data["deviceLabel"].(string)
	deviceID = strings.TrimSpace(deviceID)
	deviceLabel = strings.TrimSpace(deviceLabel)
	if deviceID == "" {
		deviceID = client.ID
	}
	if deviceLabel == "" {
		deviceLabel = "Device"
	}

	authed, err := s.resolveRegisterAuthentication(address, data)
	if err != nil {
		return nil, err
	}

	var announceAddr, announcePk string

	s.mu.Lock()
	if client.Address != "" {
		old := normalizePlatariumAddress(client.Address)
		if old != address {
			s.removeClientFromAddrLocked(old, client.ID)
		}
	}
	client.Address = address
	client.Authenticated = authed
	client.DeviceID = deviceID
	client.DeviceLabel = deviceLabel
	s.addClientToAddrLocked(address, client)
	if pk, ok := data["e2eePublicKey"].(string); ok && pk != "" {
		s.e2eePubKeys[address] = pk
		announceAddr, announcePk = address, pk
	}
	pending := s.offlineMessages[address]
	if len(pending) == 0 && addressRaw != address {
		pending = s.offlineMessages[addressRaw]
		delete(s.offlineMessages, addressRaw)
	}
	delete(s.offlineMessages, address)
	devices := s.deviceEntriesForAddrLocked(address)
	s.mu.Unlock()

	now := time.Now().Unix()
	filtered := pending[:0]
	for _, m := range pending {
		if offlineMessageAgeOK(m, now) {
			filtered = append(filtered, m)
		}
	}
	pending = filtered

	log.Printf("[MESSAGE] Client %s registered address: %s device=%s (%s) sessions=%d authenticated=%v",
		shortID(client.ID), address, deviceID, deviceLabel, len(devices), authed)

	payload := map[string]interface{}{
		"address":          address,
		"authenticated":    authed,
		"deviceId":         deviceID,
		"deviceLabel":      deviceLabel,
		"deviceCount":      len(devices),
		"devices":          devices,
		"ownDevicesOnline": devices,
	}
	client.tryWriteJSON(map[string]interface{}{
		"type": "registered",
		"data": payload,
	})

	if len(pending) > 0 {
		log.Printf("[MESSAGE] Delivering %d buffered message(s) to %s (device %s)", len(pending), address, deviceID)
		for _, m := range pending {
			msg := map[string]interface{}{
				"type": "message",
				"data": map[string]interface{}{
					"from":      m.From,
					"to":        m.To,
					"text":      m.Text,
					"timestamp": m.Timestamp,
				},
			}
			if client.Conn == nil {
				continue
			}
			client.mu.Lock()
			err := client.Conn.WriteJSON(msg)
			client.mu.Unlock()
			if err != nil {
				log.Printf("[MESSAGE] Error delivering buffered message to %s: %v", address, err)
				break
			}
		}
	}

	s.broadcastDevicesUpdate(address)

	if announcePk != "" {
		go s.broadcastE2eePubKeyAnnouncement(announceAddr, announcePk)
	}
	return payload, nil
}

// resolveRegisterAuthentication proves wallet control for an ownership session.
// No mnemonic/sig → unauthenticated claim (ok). Invalid proof → error (bind aborted).
func (s *Server) resolveRegisterAuthentication(address string, data map[string]interface{}) (authenticated bool, err error) {
	sig := strField(data, "signature")
	mnemonic := strField(data, "mnemonic")
	alphanumeric := strField(data, "alphanumeric")
	pubMain := strField(data, "pubMain")
	hasProof := (strings.TrimSpace(mnemonic) != "" && strings.TrimSpace(alphanumeric) != "") ||
		strings.HasPrefix(strings.TrimSpace(sig), "sig-core:")
	if !hasProof {
		return false, nil
	}
	s.mu.RLock()
	prove := s.proveOwnership
	s.mu.RUnlock()
	if prove == nil {
		return false, fmt.Errorf("ownership prover unavailable")
	}
	if err := prove(address, sig, mnemonic, alphanumeric, pubMain); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Server) handleDevicesList(client *Client) {
	addr := client.Address
	if addr == "" {
		return
	}
	s.mu.RLock()
	devices := s.deviceEntriesForAddrLocked(addr)
	s.mu.RUnlock()
	client.mu.Lock()
	_ = client.Conn.WriteJSON(map[string]interface{}{
		"type": "devices:update",
		"data": map[string]interface{}{
			"address":     addr,
			"deviceCount": len(devices),
			"devices":     devices,
		},
	})
	client.mu.Unlock()
}

func (s *Server) handleDevicesLogout(client *Client, data map[string]interface{}) {
	if client.Address == "" {
		return
	}
	targetDeviceID, _ := data["deviceId"].(string)
	targetDeviceID = strings.TrimSpace(targetDeviceID)
	if targetDeviceID == "" {
		return
	}
	addr := client.Address

	s.mu.Lock()
	var target *Client
	for _, c := range s.clientsByAddr[addr] {
		if c != nil && c.DeviceID == targetDeviceID {
			target = c
			break
		}
	}
	s.mu.Unlock()

	if target == nil {
		client.mu.Lock()
		_ = client.Conn.WriteJSON(map[string]interface{}{
			"type": "devices:logoutResult",
			"data": map[string]interface{}{"ok": false, "error": "device_not_found"},
		})
		client.mu.Unlock()
		return
	}

	target.mu.Lock()
	_ = target.Conn.WriteJSON(map[string]interface{}{
		"type": "forceLogout",
		"data": map[string]interface{}{
			"reason":   "remote_logout",
			"deviceId": targetDeviceID,
		},
	})
	_ = target.Conn.Close()
	target.mu.Unlock()

	client.mu.Lock()
	_ = client.Conn.WriteJSON(map[string]interface{}{
		"type": "devices:logoutResult",
		"data": map[string]interface{}{"ok": true, "deviceId": targetDeviceID},
	})
	client.mu.Unlock()
}

// handleDirectMessage routes a message to all online devices of the recipient.
func (s *Server) handleDirectMessage(sender *Client, data map[string]interface{}) {
	toRaw, _ := data["to"].(string)
	text, _ := data["text"].(string)
	from := sender.Address

	if toRaw == "" || text == "" {
		log.Printf("[MESSAGE] Invalid message format from client %s", sender.ID)
		sender.Conn.WriteJSON(map[string]interface{}{
			"type": "messageError",
			"data": map[string]interface{}{
				"error": "Invalid message format: 'to' and 'text' are required",
			},
		})
		return
	}
	if len(text) > maxDirectMessageTextBytes {
		log.Printf("[MESSAGE] Rejected oversized message from %s (%d bytes)", sender.ID, len(text))
		sender.Conn.WriteJSON(map[string]interface{}{
			"type": "messageError",
			"data": map[string]interface{}{
				"error": "Message too large",
			},
		})
		return
	}

	to := normalizePlatariumAddress(toRaw)
	purpose, _ := data["purpose"].(string)
	purpose = strings.TrimSpace(purpose)
	sendID, _ := data["sendId"].(string)
	sendID = strings.TrimSpace(sendID)
	groupProtocol := purpose == wsPurposeGroupProtocol

	writeErr := func(errMsg string) {
		payload := map[string]interface{}{
			"error": errMsg,
			"to":    to,
		}
		if sendID != "" {
			payload["sendId"] = sendID
		}
		sender.Conn.WriteJSON(map[string]interface{}{
			"type": "messageError",
			"data": payload,
		})
	}

	if from == "" {
		log.Printf("[MESSAGE] Sender %s not registered", sender.ID)
		writeErr("You must register your address first")
		return
	}

	s.mu.RLock()
	blockBook := s.blockBook
	s.mu.RUnlock()
	if blockBook != nil && blockBook.OutgoingBlocked(from, to) {
		log.Printf("[MESSAGE] Blocked send %s -> %s", from, to)
		writeErr("blocked")
		return
	}

	if groupProtocol && !s.allowGroupProtocolSend(from, time.Now().Unix()) {
		log.Printf("[MESSAGE] Group protocol rate-limited: %s -> %s", from, to)
		writeErr("group_protocol_rate_limited")
		return
	}

	s.mu.RLock()
	ce := s.contactEconomy
	s.mu.RUnlock()
	if ce != nil && !groupProtocol && !ce.CanSendFreeDM(from, to) {
		log.Printf("[MESSAGE] First-contact gate: %s -> %s requires contact request + PLP lock", from, to)
		writeErr("protocol_contact_required")
		return
	}
	if groupProtocol {
		log.Printf("[MESSAGE] Group protocol %s -> %s (first-contact bypass)", from, to)
	}

	recipients := s.snapshotClientsForAddr(to)
	if len(recipients) == 0 && toRaw != to {
		recipients = s.snapshotClientsForAddr(toRaw)
	}

	writeMessageSent := func(delivered bool, deviceCount int, devices []map[string]interface{}) {
		s.mu.RLock()
		ownDevices := s.deviceEntriesForAddrLocked(from)
		s.mu.RUnlock()
		payload := map[string]interface{}{
			"to":               to,
			"timestamp":        time.Now().Unix(),
			"delivered":        delivered,
			"deviceCount":      deviceCount,
			"devices":          devices,
			"ownDevicesOnline": ownDevices,
		}
		if sendID != "" {
			payload["sendId"] = sendID
		}
		sender.Conn.WriteJSON(map[string]interface{}{
			"type": "messageSent",
			"data": payload,
		})
	}

	now := time.Now().Unix()
	message := map[string]interface{}{
		"type": "message",
		"data": map[string]interface{}{
			"from":      from,
			"to":        to,
			"text":      text,
			"timestamp": now,
		},
	}

	if len(recipients) == 0 {
		log.Printf("[MESSAGE] Recipient %s offline on node, buffering (from %s)", to, from)
		s.mu.Lock()
		buf := s.offlineMessages[to]
		buf = append(buf, OfflineMessage{
			From:       from,
			To:         to,
			Text:       text,
			Timestamp:  now,
			BufferedAt: now,
		})
		if len(buf) > offlineMessageMaxPerRecipient {
			buf = buf[len(buf)-offlineMessageMaxPerRecipient:]
		}
		s.offlineMessages[to] = buf
		s.mu.Unlock()

		if s.nodesManager != nil {
			s.routeMessageToPeer(to, from, text)
		}

		writeMessageSent(false, 0, nil)
		return
	}

	okCount := s.fanOutJSON(to, message)
	s.mu.RLock()
	devices := s.deviceEntriesForAddrLocked(to)
	s.mu.RUnlock()

	if okCount == 0 {
		log.Printf("[MESSAGE] All sessions dead for %s; buffering", to)
		s.mu.Lock()
		buf := s.offlineMessages[to]
		buf = append(buf, OfflineMessage{
			From:       from,
			To:         to,
			Text:       text,
			Timestamp:  now,
			BufferedAt: time.Now().Unix(),
		})
		if len(buf) > offlineMessageMaxPerRecipient {
			buf = buf[len(buf)-offlineMessageMaxPerRecipient:]
		}
		s.offlineMessages[to] = buf
		s.mu.Unlock()
		writeMessageSent(false, 0, nil)
		return
	}

	log.Printf("[MESSAGE] Message delivered from %s to %s (%d/%d devices)", from, to, okCount, len(recipients))
	writeMessageSent(true, okCount, devices)

	// Mirror to sender's other devices so multi-device outbox stays in sync.
	if from != to {
		s.mu.RLock()
		own := s.snapshotClientsForAddrLocked(from)
		s.mu.RUnlock()
		for _, c := range own {
			if c == nil || c.ID == sender.ID {
				continue
			}
			c.mu.Lock()
			_ = c.Conn.WriteJSON(message)
			c.mu.Unlock()
		}
	}
}

const (
	wsPurposeGroupProtocol      = "group_protocol"
	groupProtocolRateLimit      = 120
	groupProtocolRateWindowSecs = int64(60)
)

// allowGroupProtocolSend rate-limits first-contact bypass so it cannot be used as a spam pipe.
func (s *Server) allowGroupProtocolSend(from string, now int64) bool {
	key := normalizePlatariumAddress(from)
	cutoff := now - groupProtocolRateWindowSecs
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groupProtocolHits == nil {
		s.groupProtocolHits = make(map[string][]int64)
	}
	prev := s.groupProtocolHits[key]
	kept := prev[:0]
	for _, ts := range prev {
		if ts >= cutoff {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= groupProtocolRateLimit {
		s.groupProtocolHits[key] = kept
		return false
	}
	s.groupProtocolHits[key] = append(kept, now)
	return true
}

func (s *Server) handleE2eePubKeyRequest(client *Client, data map[string]interface{}) {
	ofAddressRaw, _ := data["address"].(string)
	requestID, _ := data["requestId"].(string)
	if ofAddressRaw == "" || requestID == "" {
		return
	}
	ofAddress := normalizePlatariumAddress(ofAddressRaw)
	s.mu.RLock()
	pk := s.e2eePubKeys[ofAddress]
	if pk == "" && ofAddressRaw != ofAddress {
		pk = s.e2eePubKeys[ofAddressRaw]
	}
	s.mu.RUnlock()
	payload := map[string]interface{}{
		"address":   ofAddress,
		"requestId": requestID,
	}
	if pk != "" {
		payload["publicKey"] = pk
	}
	_ = client.Conn.WriteJSON(map[string]interface{}{
		"type": "e2eePubKey",
		"data": payload,
	})
}

func (s *Server) routeMessageToPeer(to, from, text string) {
	messageData := map[string]interface{}{
		"type": "message:route",
		"data": map[string]interface{}{
			"from":      from,
			"to":        to,
			"text":      text,
			"timestamp": time.Now().Unix(),
		},
	}

	if s.nodesManager != nil {
		s.nodesManager.BroadcastBlockchainEvent("message:route", messageData["data"].(map[string]interface{}), "")
	}
}

func (s *Server) HandleIncomingPeerMessage(data map[string]interface{}) {
	toRaw, _ := data["to"].(string)
	fromRaw, _ := data["from"].(string)
	text, _ := data["text"].(string)
	if toRaw == "" || fromRaw == "" || text == "" {
		return
	}
	to := normalizePlatariumAddress(toRaw)
	from := normalizePlatariumAddress(fromRaw)

	message := map[string]interface{}{
		"type": "message",
		"data": map[string]interface{}{
			"from":      from,
			"to":        to,
			"text":      text,
			"timestamp": data["timestamp"],
		},
	}

	ok := s.fanOutJSON(to, message)
	if ok > 0 {
		log.Printf("[MESSAGE] Message routed from peer: %s -> %s (%d devices)", from, to, ok)
		return
	}

	log.Printf("[MESSAGE] Recipient %s offline on this node (peer route), buffering message", to)
	s.mu.Lock()
	ts := int64(0)
	switch v := data["timestamp"].(type) {
	case int64:
		ts = v
	case float64:
		ts = int64(v)
	case int:
		ts = int64(v)
	}
	if ts == 0 {
		ts = time.Now().Unix()
	}
	queuedAt := time.Now().Unix()
	buf := s.offlineMessages[to]
	buf = append(buf, OfflineMessage{
		From:       from,
		To:         to,
		Text:       text,
		Timestamp:  ts,
		BufferedAt: queuedAt,
	})
	if len(buf) > offlineMessageMaxPerRecipient {
		buf = buf[len(buf)-offlineMessageMaxPerRecipient:]
	}
	s.offlineMessages[to] = buf
	s.mu.Unlock()
}

func (s *Server) LookupE2eePubKey(address string) string {
	norm := normalizePlatariumAddress(address)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if pk := s.e2eePubKeys[norm]; pk != "" {
		return pk
	}
	return s.e2eePubKeys[address]
}

func (s *Server) broadcastE2eePubKeyAnnouncement(addr, publicKey string) {
	if publicKey == "" || addr == "" {
		return
	}
	payload := map[string]interface{}{
		"type": "e2eePubKey",
		"data": map[string]interface{}{
			"address":   addr,
			"publicKey": publicKey,
		},
	}
	s.mu.RLock()
	snapshot := make([]*Client, 0, len(s.clients))
	for _, c := range s.clients {
		snapshot = append(snapshot, c)
	}
	s.mu.RUnlock()
	for _, c := range snapshot {
		if c == nil {
			continue
		}
		c.mu.Lock()
		_ = c.Conn.WriteJSON(payload)
		c.mu.Unlock()
	}
}

func (s *Server) handleProtocolContactQuery(client *Client, data map[string]interface{}) {
	peerRaw, _ := data["peer"].(string)
	requestID, _ := data["requestId"].(string)
	from := client.Address
	s.mu.RLock()
	ce := s.contactEconomy
	s.mu.RUnlock()
	established := true
	if ce != nil && ce.Config().Enabled {
		established = ce.HasProtocolContact(from, peerRaw)
	}
	_ = client.Conn.WriteJSON(map[string]interface{}{
		"type": "protocolContactResult",
		"data": map[string]interface{}{
			"peer":        normalizePlatariumAddress(peerRaw),
			"established": established,
			"requestId":   requestID,
		},
	})
}

func (s *Server) handleContactRequestWS(client *Client, data map[string]interface{}) {
	s.mu.RLock()
	ce := s.contactEconomy
	s.mu.RUnlock()
	if ce == nil {
		_ = client.Conn.WriteJSON(map[string]interface{}{
			"type": "contactRequestError",
			"data": map[string]interface{}{"error": "contact economy unavailable"},
		})
		return
	}
	req := contacteconomy.ContactRequest{
		RequestID:        strField(data, "requestId"),
		Sender:           client.Address,
		Receiver:         strField(data, "receiver"),
		SenderPubKey:     strField(data, "senderPublicKey"),
		ReceiverPubKey:   strField(data, "receiverPublicKey"),
		EncryptedPayload: strField(data, "encryptedPayload"),
		LockTxHash:       strField(data, "lockTxHash"),
	}
	if amt, ok := data["amountUplp"].(float64); ok {
		req.AmountUplp = uint64(amt)
	}
	created, err := ce.CreateRequest(req)
	if err != nil {
		_ = client.Conn.WriteJSON(map[string]interface{}{
			"type": "contactRequestError",
			"data": map[string]interface{}{"error": err.Error()},
		})
		return
	}
	s.DeliverContactRequest(created)
	_ = client.Conn.WriteJSON(map[string]interface{}{
		"type": "contactRequestAck",
		"data": map[string]interface{}{"request": created},
	})
}

func (s *Server) handleContactRespondWS(client *Client, data map[string]interface{}) {
	ack, err := s.applyContactRespondWS(client, data)
	if err != nil {
		client.tryWriteJSON(map[string]interface{}{
			"type": "contactRespondError",
			"data": map[string]interface{}{"error": err.Error()},
		})
		return
	}
	client.tryWriteJSON(map[string]interface{}{
		"type": "contactRespondAck",
		"data": ack,
	})
}

// applyContactRespondWS resolves authenticated owner and mints owned: via protocol helpers.
// Empty signature without auth fails closed — no Respond / XP / settle side effects.
func (s *Server) applyContactRespondWS(client *Client, data map[string]interface{}) (map[string]interface{}, error) {
	s.mu.RLock()
	ce := s.contactEconomy
	s.mu.RUnlock()
	if ce == nil {
		return nil, fmt.Errorf("contact economy unavailable")
	}
	requestID := strField(data, "requestId")
	outcome := strField(data, "outcome")
	verified, sig, err := prepareContactRespondOwnership(client, data)
	if err != nil {
		return nil, err
	}
	enc := strField(data, "encryptedResponse")
	req, err := ce.Respond(requestID, verified, outcome, sig)
	if err != nil {
		return nil, err
	}
	if outcome == contacteconomy.OutcomeAccepted {
		ce.AddXP(verified, 25)
		ce.AddXP(req.Sender, 10)
	}
	s.NotifyContactResolved(req, enc)
	intent := protocol.ContactSettleFromRequest(req, "")
	return map[string]interface{}{
		"request":      req,
		"settleIntent": intent,
	}, nil
}

// prepareContactRespondOwnership uses AuthenticatedOwner only (never claimed Address alone)
// and mints via protocol.MintOwnedProof after ResolveAuthenticatedOwner.
func prepareContactRespondOwnership(client *Client, data map[string]interface{}) (verified, sig string, err error) {
	auth := ""
	if client != nil {
		auth = client.AuthenticatedOwner()
	}
	claimed := strField(data, "actor")
	if claimed == "" {
		claimed = auth
	}
	verified, err = protocol.ResolveAuthenticatedOwner(claimed, auth)
	if err != nil {
		return "", "", err
	}
	sig = strField(data, "signature")
	if err := protocol.RejectClientOwnedProof(sig); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(sig) == "" {
		// Session proved ownership at register; Gateway-mint owned: via shared helper.
		sig, err = protocol.MintOwnedProof(verified)
		if err != nil {
			return "", "", err
		}
	}
	return verified, sig, nil
}

func (s *Server) handleContactPricingAnnounce(client *Client, data map[string]interface{}) {
	s.mu.RLock()
	ce := s.contactEconomy
	prove := s.proveOwnership
	s.mu.RUnlock()
	if ce == nil {
		return
	}
	addr := strings.TrimSpace(client.AuthenticatedOwner())
	if addr == "" {
		_ = client.Conn.WriteJSON(map[string]interface{}{
			"type": "contactPricingError",
			"data": map[string]interface{}{"error": "authenticated address required"},
		})
		return
	}
	claimed := strField(data, "address")
	if claimed == "" {
		claimed = addr
	}
	if _, err := protocol.ResolveAuthenticatedOwner(claimed, addr); err != nil {
		_ = client.Conn.WriteJSON(map[string]interface{}{
			"type": "contactPricingError",
			"data": map[string]interface{}{"error": err.Error()},
		})
		return
	}
	sig := strField(data, "signature")
	mnemonic := strField(data, "mnemonic")
	alphanumeric := strField(data, "alphanumeric")
	pubMain := strField(data, "pubMain")
	if prove == nil {
		_ = client.Conn.WriteJSON(map[string]interface{}{
			"type": "contactPricingError",
			"data": map[string]interface{}{"error": "ownership prover unavailable"},
		})
		return
	}
	if err := prove(addr, sig, mnemonic, alphanumeric, pubMain); err != nil {
		_ = client.Conn.WriteJSON(map[string]interface{}{
			"type": "contactPricingError",
			"data": map[string]interface{}{"error": err.Error()},
		})
		return
	}
	p := contacteconomy.PricingAnnounce{
		Address:   addr,
		Signature: sig,
		Blocked:   false,
	}
	if v, ok := data["blocked"].(bool); ok {
		p.Blocked = v
	}
	if v, ok := data["unknownFeeUplp"].(float64); ok {
		p.UnknownFeeUplp = uint64(v)
	}
	if v, ok := data["verifiedFeeUplp"].(float64); ok {
		p.VerifiedFeeUplp = uint64(v)
	}
	out, err := ce.SetPricing(p)
	if err != nil {
		_ = client.Conn.WriteJSON(map[string]interface{}{
			"type": "contactPricingError",
			"data": map[string]interface{}{"error": err.Error()},
		})
		return
	}
	_ = client.Conn.WriteJSON(map[string]interface{}{
		"type": "contactPricingAck",
		"data": map[string]interface{}{"pricing": out},
	})
}

func strField(data map[string]interface{}, key string) string {
	v, _ := data[key].(string)
	return v
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

func (s *Server) DeliverContactRequest(req contacteconomy.ContactRequest) {
	payload := map[string]interface{}{
		"type": "contactRequest",
		"data": map[string]interface{}{
			"requestId":         req.RequestID,
			"sender":            req.Sender,
			"receiver":          req.Receiver,
			"senderPublicKey":   req.SenderPubKey,
			"receiverPublicKey": req.ReceiverPubKey,
			"encryptedPayload":  req.EncryptedPayload,
			"timestamp":         req.Timestamp,
			"expiresAt":         req.ExpiresAt,
			"amountUplp":        req.AmountUplp,
			"lockTxHash":        req.LockTxHash,
		},
	}
	to := normalizePlatariumAddress(req.Receiver)
	if s.fanOutJSON(to, payload) > 0 {
		return
	}
	text, _ := json.Marshal(payload)
	s.mu.Lock()
	now := time.Now().Unix()
	buf := s.offlineMessages[to]
	buf = append(buf, OfflineMessage{
		From:       req.Sender,
		To:         to,
		Text:       string(text),
		Timestamp:  now,
		BufferedAt: now,
	})
	s.offlineMessages[to] = buf
	s.mu.Unlock()
}

func (s *Server) NotifyContactResolved(req contacteconomy.ContactRequest, encryptedResponse string) {
	payload := map[string]interface{}{
		"type": "contactResolved",
		"data": map[string]interface{}{
			"requestId":         req.RequestID,
			"status":            req.Status,
			"settleOutcome":     req.SettleOutcome,
			"sender":            req.Sender,
			"receiver":          req.Receiver,
			"encryptedResponse": encryptedResponse,
		},
	}
	for _, addr := range []string{req.Sender, req.Receiver} {
		a := normalizePlatariumAddress(addr)
		_ = s.fanOutJSON(a, payload)
	}
}
