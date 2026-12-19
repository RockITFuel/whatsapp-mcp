package main

// Poll results. A vote arrives encrypted and names its choices only as SHA-256 hashes of the
// option texts, so the bridge keeps every poll's options (polls) to decode votes, and the latest
// vote per voter (poll_votes): a voter who changes their mind replaces their earlier vote.
// In 1:1 chats WhatsApp may send the poll under a phone-number JID and the vote under its LID
// (or vice versa), so lookups resolve LID/PN aliases and fall back to matching by poll ID.
// History sync (including POST /api/polls/resync) also ingests poll creations and poll updates.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func (store *MessageStore) initPolls() error {
	_, err := store.db.Exec(`
		CREATE TABLE IF NOT EXISTS polls (
			id TEXT,
			chat_jid TEXT,
			question TEXT,
			options TEXT,
			multiple BOOLEAN,
			created_at TIMESTAMP,
			PRIMARY KEY (id, chat_jid)
		);
		CREATE TABLE IF NOT EXISTS poll_votes (
			poll_id TEXT,
			chat_jid TEXT,
			voter TEXT,
			options TEXT,
			voted_at TIMESTAMP,
			PRIMARY KEY (poll_id, chat_jid, voter)
		);
	`)
	return err
}

// StorePoll keeps a poll's question and options (as JSON) so its votes can be decoded later.
func (store *MessageStore) StorePoll(id, chatJID, question string, options []string, multiple bool, createdAt time.Time) error {
	encoded, err := json.Marshal(options)
	if err != nil {
		return err
	}
	_, err = store.db.Exec(
		"INSERT OR IGNORE INTO polls (id, chat_jid, question, options, multiple, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		id, chatJID, question, string(encoded), multiple, createdAt,
	)
	return err
}

// aliasChatJIDs returns chatJID followed by its LID or phone-number peer JID when known in the store.
func aliasChatJIDs(ctx context.Context, client *whatsmeow.Client, chatJID string) []string {
	result := []string{chatJID}
	if client == nil || client.Store == nil || client.Store.LIDs == nil {
		return result
	}
	jid, err := types.ParseJID(chatJID)
	if err != nil {
		return result
	}
	jid = jid.ToNonAD()
	var peer types.JID
	switch jid.Server {
	case types.HiddenUserServer:
		peer, err = client.Store.LIDs.GetPNForLID(ctx, jid)
	case types.DefaultUserServer:
		peer, err = client.Store.LIDs.GetLIDForPN(ctx, jid)
	default:
		return result
	}
	if err == nil && !peer.IsEmpty() {
		peerStr := peer.ToNonAD().String()
		if peerStr != chatJID {
			result = append(result, peerStr)
		}
	}
	return result
}

func (store *MessageStore) findPoll(id string, chatJIDs []string) (string, []string, error) {
	var canonicalChatJID string
	var encoded string
	for _, candidate := range chatJIDs {
		err := store.db.QueryRow("SELECT chat_jid, options FROM polls WHERE id = ? AND chat_jid = ?", id, candidate).Scan(&canonicalChatJID, &encoded)
		if err == nil {
			var options []string
			if err := json.Unmarshal([]byte(encoded), &options); err != nil {
				return "", nil, err
			}
			return canonicalChatJID, options, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", nil, err
		}
	}
	err := store.db.QueryRow("SELECT chat_jid, options FROM polls WHERE id = ? LIMIT 1", id).Scan(&canonicalChatJID, &encoded)
	if err != nil {
		return "", nil, err
	}
	var options []string
	if err := json.Unmarshal([]byte(encoded), &options); err != nil {
		return "", nil, err
	}
	return canonicalChatJID, options, nil
}

func decodePollVote(options []string, selectedHashes [][]byte) []string {
	byHash := make(map[string]string, len(options))
	for i, hash := range whatsmeow.HashPollOptions(options) {
		byHash[hex.EncodeToString(hash)] = options[i]
	}
	selected := make([]string, 0, len(selectedHashes))
	for _, hash := range selectedHashes {
		if name, ok := byHash[hex.EncodeToString(hash)]; ok {
			selected = append(selected, name)
		}
	}
	return selected
}

// StorePollVote records a voter's current choice; an empty choice means they withdrew their vote.
func (store *MessageStore) StorePollVote(pollID, chatJID, voter string, options []string, votedAt time.Time) error {
	encoded, err := json.Marshal(options)
	if err != nil {
		return err
	}
	_, err = store.db.Exec(
		"INSERT OR REPLACE INTO poll_votes (poll_id, chat_jid, voter, options, voted_at) VALUES (?, ?, ?, ?, ?)",
		pollID, chatJID, voter, string(encoded), votedAt,
	)
	return err
}

// StorePollVoteIfNewer stores a vote only when no newer vote already exists for that voter.
func (store *MessageStore) StorePollVoteIfNewer(pollID, chatJID, voter string, options []string, votedAt time.Time) error {
	var existing time.Time
	err := store.db.QueryRow(
		"SELECT voted_at FROM poll_votes WHERE poll_id = ? AND chat_jid = ? AND voter = ?",
		pollID, chatJID, voter,
	).Scan(&existing)
	if err == nil && votedAt.Before(existing) {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return store.StorePollVote(pollID, chatJID, voter, options, votedAt)
}

func pollCreation(m *waE2E.Message) *waE2E.PollCreationMessage {
	m = unwrapMessage(m)
	if m == nil {
		return nil
	}
	for _, creation := range []*waE2E.PollCreationMessage{
		m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(),
		m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6(),
	} {
		if creation != nil {
			return creation
		}
	}
	return nil
}

func pollCreationOptions(creation *waE2E.PollCreationMessage) []string {
	options := make([]string, 0, len(creation.GetOptions()))
	for _, option := range creation.GetOptions() {
		options = append(options, option.GetOptionName())
	}
	return options
}

func (store *MessageStore) messageExists(id, chatJID string) bool {
	var exists int
	err := store.db.QueryRow("SELECT 1 FROM messages WHERE id = ? AND chat_jid = ? LIMIT 1", id, chatJID).Scan(&exists)
	return err == nil
}

// handlePollMessage stores poll creations (also as a readable "[poll]" message) and decodes votes.
// It returns true when it handled the message, so handleMessage stores nothing more.
func handlePollMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) bool {
	chatJID := msg.Info.Chat.String()
	aliases := aliasChatJIDs(context.Background(), client, chatJID)

	if creation := pollCreation(msg.Message); creation != nil {
		canonicalChatJID := chatJID
		if existingChatJID, _, err := messageStore.findPoll(msg.Info.ID, aliases); err == nil && existingChatJID != "" {
			canonicalChatJID = existingChatJID
		}
		options := pollCreationOptions(creation)
		if err := messageStore.StorePoll(msg.Info.ID, canonicalChatJID, creation.GetName(), options, creation.GetSelectableOptionsCount() != 1, msg.Info.Timestamp); err != nil {
			logger.Warnf("Failed to store poll: %v", err)
		}
		if !messageStore.messageExists(msg.Info.ID, canonicalChatJID) {
			text := fmt.Sprintf("[poll] %s: %s", creation.GetName(), strings.Join(options, " / "))
			if err := messageStore.StoreMessage(msg.Info.ID, canonicalChatJID, msg.Info.Sender.User, text, msg.Info.Timestamp, msg.Info.IsFromMe, "", "", "", nil, nil, nil, 0); err != nil {
				logger.Warnf("Failed to store poll message: %v", err)
			}
		}
		return true
	}

	update := msg.Message.GetPollUpdateMessage()
	if update == nil {
		return false
	}
	pollID := update.GetPollCreationMessageKey().GetID()
	vote, err := client.DecryptPollVote(context.Background(), msg)
	if err != nil {
		logger.Warnf("Failed to decrypt vote on poll %s: %v", pollID, err)
		return true
	}
	canonicalChatJID, options, err := messageStore.findPoll(pollID, aliases)
	if err != nil {
		logger.Warnf("Vote on unknown poll %s: %v", pollID, err)
		return true
	}
	selected := decodePollVote(options, vote.GetSelectedOptions())
	if err := messageStore.StorePollVoteIfNewer(pollID, canonicalChatJID, msg.Info.Sender.User, selected, msg.Info.Timestamp); err != nil {
		logger.Warnf("Failed to store vote: %v", err)
		return true
	}
	fmt.Printf("[%s] vote %s on poll %s (chat %s): %s\n", msg.Info.Timestamp.Format("2006-01-02 15:04:05"), msg.Info.Sender.User, pollID, canonicalChatJID, strings.Join(selected, ", "))
	return true
}

func pollUpdateTimestampMS(update *waWeb.PollUpdate, fallbackMS int64) int64 {
	if ms := update.GetSenderTimestampMS(); ms > 0 {
		return ms
	}
	if ms := update.GetServerTimestampMS(); ms > 0 {
		return ms
	}
	return fallbackMS
}

func pollUpdateVoter(client *whatsmeow.Client, update *waWeb.PollUpdate, chatJID string) string {
	key := update.GetPollUpdateMessageKey()
	if key != nil && key.GetFromMe() {
		if client != nil && client.Store != nil {
			if client.Store.ID != nil && client.Store.ID.User != "" {
				return client.Store.ID.User
			}
			if !client.Store.LID.IsEmpty() {
				return client.Store.LID.User
			}
		}
		return "me"
	}
	raw := ""
	if key != nil && key.GetParticipant() != "" {
		raw = key.GetParticipant()
	} else if key != nil && key.GetRemoteJID() != "" {
		raw = key.GetRemoteJID()
	} else {
		raw = chatJID
	}
	if jid, err := types.ParseJID(raw); err == nil && jid.User != "" {
		return jid.User
	}
	return raw
}

func historyMessageSender(client *whatsmeow.Client, wmi *waWeb.WebMessageInfo, chatJID string) (string, bool) {
	isFromMe := false
	key := wmi.GetKey()
	if key != nil && key.FromMe != nil {
		isFromMe = *key.FromMe
	}
	if isFromMe {
		if client != nil && client.Store != nil && client.Store.ID != nil {
			return client.Store.ID.User, true
		}
		return "me", true
	}
	if key != nil && key.GetParticipant() != "" {
		if jid, err := types.ParseJID(key.GetParticipant()); err == nil && jid.User != "" {
			return jid.User, false
		}
		return key.GetParticipant(), false
	}
	if jid, err := types.ParseJID(chatJID); err == nil && jid.User != "" {
		return jid.User, false
	}
	return chatJID, false
}

// handleHistoryPollMessage ingests poll creations and poll updates from a HistorySync WebMessageInfo.
func handleHistoryPollMessage(client *whatsmeow.Client, store *MessageStore, chatJID string, wmi *waWeb.WebMessageInfo, logger waLog.Logger) (bool, int) {
	if wmi == nil {
		return false, 0
	}
	creation := pollCreation(wmi.GetMessage())
	updates := wmi.GetPollUpdates()
	if creation == nil && len(updates) == 0 {
		return false, 0
	}
	pollID := wmi.GetKey().GetID()
	if pollID == "" {
		return false, 0
	}
	msgTS := int64(wmi.GetMessageTimestamp())
	createdAt := time.Unix(msgTS, 0)
	aliases := aliasChatJIDs(context.Background(), client, chatJID)

	storedPoll := false
	canonicalChatJID, options, findErr := store.findPoll(pollID, aliases)
	if findErr != nil {
		canonicalChatJID = chatJID
		if creation != nil {
			options = pollCreationOptions(creation)
			if err := store.StorePoll(pollID, canonicalChatJID, creation.GetName(), options, creation.GetSelectableOptionsCount() != 1, createdAt); err != nil {
				logger.Warnf("Failed to store history poll %s: %v", pollID, err)
			} else {
				storedPoll = true
			}
		}
	}
	if creation != nil && !store.messageExists(pollID, canonicalChatJID) {
		sender, isFromMe := historyMessageSender(client, wmi, canonicalChatJID)
		text := fmt.Sprintf("[poll] %s: %s", creation.GetName(), strings.Join(options, " / "))
		if err := store.StoreMessage(pollID, canonicalChatJID, sender, text, createdAt, isFromMe, "", "", "", nil, nil, nil, 0); err != nil {
			logger.Warnf("Failed to store history poll message %s: %v", pollID, err)
		}
	}

	if len(options) == 0 || len(updates) == 0 {
		return storedPoll, 0
	}

	sorted := make([]*waWeb.PollUpdate, len(updates))
	copy(sorted, updates)
	fallbackMS := msgTS * 1000
	sort.SliceStable(sorted, func(i, j int) bool {
		return pollUpdateTimestampMS(sorted[i], fallbackMS) < pollUpdateTimestampMS(sorted[j], fallbackMS)
	})

	storedVotes := 0
	for _, update := range sorted {
		if update == nil || update.GetVote() == nil {
			continue
		}
		voter := pollUpdateVoter(client, update, chatJID)
		tsMS := pollUpdateTimestampMS(update, fallbackMS)
		votedAt := createdAt
		if tsMS > 0 {
			votedAt = time.UnixMilli(tsMS)
		}
		selected := decodePollVote(options, update.GetVote().GetSelectedOptions())
		if err := store.StorePollVoteIfNewer(pollID, canonicalChatJID, voter, selected, votedAt); err != nil {
			logger.Warnf("Failed to store history vote on poll %s: %v", pollID, err)
			continue
		}
		storedVotes++
		fmt.Printf("[%s] history vote %s on poll %s (chat %s): %s\n", votedAt.Format("2006-01-02 15:04:05"), voter, pollID, canonicalChatJID, strings.Join(selected, ", "))
	}
	return storedPoll, storedVotes
}

type pollSyncSummary struct {
	SyncType      string
	Conversations int
	Messages      int
	PollsSynced   int
	VotesSynced   int
}

var pollSyncWaiters struct {
	sync.Mutex
	channels []chan pollSyncSummary
}

func registerPollSyncWaiter() (chan pollSyncSummary, func()) {
	ch := make(chan pollSyncSummary, 4)
	pollSyncWaiters.Lock()
	pollSyncWaiters.channels = append(pollSyncWaiters.channels, ch)
	pollSyncWaiters.Unlock()
	cleanup := func() {
		pollSyncWaiters.Lock()
		defer pollSyncWaiters.Unlock()
		for i, c := range pollSyncWaiters.channels {
			if c == ch {
				pollSyncWaiters.channels = append(pollSyncWaiters.channels[:i], pollSyncWaiters.channels[i+1:]...)
				break
			}
		}
	}
	return ch, cleanup
}

func notifyPollSyncWaiters(summary pollSyncSummary) {
	pollSyncWaiters.Lock()
	channels := append([]chan pollSyncSummary(nil), pollSyncWaiters.channels...)
	pollSyncWaiters.Unlock()
	for _, ch := range channels {
		select {
		case ch <- summary:
		default:
		}
	}
}

type PollResyncRequest struct {
	ChatJID string `json:"chat_jid"`
	Count   int    `json:"count,omitempty"`
}

type PollResyncResponse struct {
	Success       bool   `json:"success"`
	Message       string `json:"message"`
	ChatJID       string `json:"chat_jid"`
	AnchorJID     string `json:"anchor_jid,omitempty"`
	AnchorMsgID   string `json:"anchor_msg_id,omitempty"`
	PollsSynced   int    `json:"polls_synced"`
	VotesSynced   int    `json:"votes_synced"`
	Conversations int    `json:"conversations"`
}

func (store *MessageStore) latestAnchorMessage(chatJID string) (*types.MessageInfo, error) {
	var id string
	var isFromMe bool
	var ts time.Time
	err := store.db.QueryRow(
		"SELECT id, is_from_me, timestamp FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT 1",
		chatJID,
	).Scan(&id, &isFromMe, &ts)
	if err != nil {
		return nil, err
	}
	jid, err := types.ParseJID(chatJID)
	if err != nil {
		return nil, err
	}
	return &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     jid.ToNonAD(),
			IsFromMe: isFromMe,
		},
		ID:        id,
		Timestamp: ts,
	}, nil
}

func orderedAnchorJIDs(aliases []string) []string {
	lids := make([]string, 0, len(aliases))
	others := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		if strings.HasSuffix(alias, "@"+types.HiddenUserServer) {
			lids = append(lids, alias)
		} else {
			others = append(others, alias)
		}
	}
	return append(lids, others...)
}

// registerPollRoutes adds POST /api/polls/resync: requests an ON_DEMAND history sync for one chat
// so poll updates that arrived while the bridge missed their poll row are decoded from history.
func registerPollRoutes(client *whatsmeow.Client, store *MessageStore) {
	http.HandleFunc("/api/polls/resync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req PollResyncRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		req.ChatJID = strings.TrimSpace(req.ChatJID)
		if req.ChatJID == "" {
			http.Error(w, "chat_jid is required", http.StatusBadRequest)
			return
		}
		count := req.Count
		if count <= 0 {
			count = 50
		}
		if count > 100 {
			count = 100
		}
		if !client.IsConnected() {
			writeJSON(w, false, PollResyncResponse{ChatJID: req.ChatJID, Message: "Not connected to WhatsApp"})
			return
		}

		aliases := orderedAnchorJIDs(aliasChatJIDs(r.Context(), client, req.ChatJID))
		anchors := make([]*types.MessageInfo, 0, len(aliases))
		for _, jid := range aliases {
			if info, err := store.latestAnchorMessage(jid); err == nil {
				anchors = append(anchors, info)
			}
		}
		if len(anchors) == 0 {
			writeJSON(w, false, PollResyncResponse{ChatJID: req.ChatJID, Message: "No anchor message found for chat or its aliases"})
			return
		}

		resp := PollResyncResponse{ChatJID: req.ChatJID}
		var lastErr error
		for i, anchor := range anchors {
			if i >= 2 {
				break
			}
			ch, cleanup := registerPollSyncWaiter()
			reqMsg := client.BuildHistorySyncRequest(anchor, count)
			_, err := client.SendPeerMessage(r.Context(), reqMsg)
			if err != nil {
				cleanup()
				lastErr = err
				continue
			}
			resp.AnchorJID = anchor.Chat.String()
			resp.AnchorMsgID = anchor.ID
			deadline := time.After(15 * time.Second)
			gotOnDemand := false
			for !gotOnDemand {
				select {
				case summary := <-ch:
					if summary.SyncType != "ON_DEMAND" {
						continue
					}
					gotOnDemand = true
					resp.Conversations += summary.Conversations
					resp.PollsSynced += summary.PollsSynced
					resp.VotesSynced += summary.VotesSynced
				case <-deadline:
					gotOnDemand = true
				case <-r.Context().Done():
					cleanup()
					writeJSON(w, false, PollResyncResponse{ChatJID: req.ChatJID, AnchorJID: resp.AnchorJID, AnchorMsgID: resp.AnchorMsgID, Message: "Request cancelled"})
					return
				}
			}
			cleanup()
			if resp.Conversations > 0 || resp.PollsSynced > 0 || resp.VotesSynced > 0 {
				break
			}
		}

		if lastErr != nil && resp.AnchorMsgID == "" {
			writeJSON(w, false, PollResyncResponse{ChatJID: req.ChatJID, Message: fmt.Sprintf("Failed to send history sync request: %v", lastErr)})
			return
		}
		resp.Success = true
		resp.Message = fmt.Sprintf("Poll resync complete (%d conversations, %d polls, %d votes)", resp.Conversations, resp.PollsSynced, resp.VotesSynced)
		writeJSON(w, true, resp)
	})
}
