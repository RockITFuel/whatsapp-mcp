package main

import (
	"database/sql"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func newTestMessageStore(t *testing.T) *MessageStore {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
		CREATE TABLE messages (
			id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP, is_from_me BOOLEAN,
			media_type TEXT, filename TEXT, url TEXT, media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB,
			file_length INTEGER, reply_to_id TEXT, PRIMARY KEY (id, chat_jid)
		);
	`); err != nil {
		t.Fatalf("create tables: %v", err)
	}
	store := &MessageStore{db: db}
	if err := store.initPolls(); err != nil {
		t.Fatalf("initPolls: %v", err)
	}
	return store
}

func TestFindPollAcrossAliasesAndFallback(t *testing.T) {
	store := newTestMessageStore(t)
	created := time.Date(2026, 12, 19, 19, 29, 20, 0, time.UTC)
	if err := store.StorePoll("POLL1", "31681874470@s.whatsapp.net", "Welke?", []string{"A", "B", "C"}, false, created); err != nil {
		t.Fatalf("StorePoll: %v", err)
	}

	canonical, opts, err := store.findPoll("POLL1", []string{"131799728574622@lid", "31681874470@s.whatsapp.net"})
	if err != nil {
		t.Fatalf("findPoll alias: %v", err)
	}
	if canonical != "31681874470@s.whatsapp.net" || len(opts) != 3 {
		t.Fatalf("got (%q, %v), want (31681874470@s.whatsapp.net, 3 opts)", canonical, opts)
	}

	canonical, opts, err = store.findPoll("POLL1", []string{"131799728574622@lid"})
	if err != nil {
		t.Fatalf("findPoll fallback: %v", err)
	}
	if canonical != "31681874470@s.whatsapp.net" || opts[1] != "B" {
		t.Fatalf("got (%q, %v), want fallback match", canonical, opts)
	}
}

func TestDecodePollVoteAndIfNewer(t *testing.T) {
	store := newTestMessageStore(t)
	options := []string{"Optie A", "Optie B", "Optie C"}
	hashes := whatsmeow.HashPollOptions(options)
	selected := decodePollVote(options, [][]byte{hashes[2], hashes[0]})
	if len(selected) != 2 || selected[0] != "Optie C" || selected[1] != "Optie A" {
		t.Fatalf("unexpected decoded vote: %v", selected)
	}

	t1 := time.Date(2026, 12, 19, 19, 30, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Second)
	if err := store.StorePollVoteIfNewer("P1", "c@s.whatsapp.net", "131799728574622", []string{"Optie B"}, t2); err != nil {
		t.Fatalf("store newer: %v", err)
	}
	if err := store.StorePollVoteIfNewer("P1", "c@s.whatsapp.net", "131799728574622", []string{"Optie A"}, t1); err != nil {
		t.Fatalf("store older: %v", err)
	}
	var got string
	if err := store.db.QueryRow("SELECT options FROM poll_votes WHERE poll_id = ? AND voter = ?", "P1", "131799728574622").Scan(&got); err != nil {
		t.Fatalf("query vote: %v", err)
	}
	if got != `["Optie B"]` {
		t.Fatalf("older vote overwrote newer: got %s", got)
	}
}

func TestPollCreationUnwrapsEphemeral(t *testing.T) {
	wrapped := &waE2E.Message{
		EphemeralMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{
				PollCreationMessageV3: &waE2E.PollCreationMessage{
					Name: proto.String("Wrapped"),
				},
			},
		},
	}
	got := pollCreation(wrapped)
	if got == nil || got.GetName() != "Wrapped" {
		t.Fatalf("expected unwrapped poll creation, got %v", got)
	}
}

func TestHandleHistoryPollMessage(t *testing.T) {
	store := newTestMessageStore(t)
	logger := waLog.Noop
	options := []string{"Optie A", "Optie B", "Optie C"}
	hashes := whatsmeow.HashPollOptions(options)

	if err := store.StorePoll("HIST1", "31681874470@s.whatsapp.net", "Boss 1?", options, false, time.Unix(1797704960, 0)); err != nil {
		t.Fatalf("StorePoll: %v", err)
	}

	wmi := &waWeb.WebMessageInfo{
		Key: &waCommon.MessageKey{
			RemoteJID: proto.String("131799728574622@lid"),
			FromMe:    proto.Bool(true),
			ID:        proto.String("HIST1"),
		},
		MessageTimestamp: proto.Uint64(1797704960),
		Message: &waE2E.Message{
			PollCreationMessageV3: &waE2E.PollCreationMessage{
				Name: proto.String("Boss 1?"),
				Options: []*waE2E.PollCreationMessage_Option{
					{OptionName: proto.String("Optie A")},
					{OptionName: proto.String("Optie B")},
					{OptionName: proto.String("Optie C")},
				},
				SelectableOptionsCount: proto.Uint32(1),
			},
		},
		PollUpdates: []*waWeb.PollUpdate{
			{
				PollUpdateMessageKey: &waCommon.MessageKey{
					RemoteJID: proto.String("131799728574622@lid"),
					FromMe:    proto.Bool(false),
				},
				SenderTimestampMS: proto.Int64(1797705020000),
				Vote:              &waE2E.PollVoteMessage{SelectedOptions: [][]byte{hashes[1]}},
			},
			{
				PollUpdateMessageKey: &waCommon.MessageKey{
					RemoteJID: proto.String("131799728574622@lid"),
					FromMe:    proto.Bool(false),
				},
				SenderTimestampMS: proto.Int64(1797705000000),
				Vote:              &waE2E.PollVoteMessage{SelectedOptions: [][]byte{hashes[0]}},
			},
		},
	}

	storedPoll, storedVotes := handleHistoryPollMessage(nil, store, "131799728574622@lid", wmi, logger)
	if storedPoll {
		t.Fatalf("expected existing poll not to be duplicated")
	}
	if storedVotes != 2 {
		t.Fatalf("expected 2 votes processed, got %d", storedVotes)
	}
	var pollCount int
	store.db.QueryRow("SELECT COUNT(*) FROM polls WHERE id = ?", "HIST1").Scan(&pollCount)
	if pollCount != 1 {
		t.Fatalf("expected 1 poll row, got %d", pollCount)
	}
	var chatJID, gotOpts string
	if err := store.db.QueryRow("SELECT chat_jid, options FROM poll_votes WHERE poll_id = ?", "HIST1").Scan(&chatJID, &gotOpts); err != nil {
		t.Fatalf("query stored vote: %v", err)
	}
	if chatJID != "31681874470@s.whatsapp.net" || gotOpts != `["Optie B"]` {
		t.Fatalf("got (%q, %s), want (31681874470@s.whatsapp.net, [\"Optie B\"])", chatJID, gotOpts)
	}
}
