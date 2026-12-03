package main

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/igor/shelfy/internal/dispatcher"
	"github.com/igor/shelfy/internal/telegram"
)

func TestDispatchNewUpdatesSkipsReplay(t *testing.T) {
	var dispatched []int64
	var offset int64
	var err error
	mailboxes := dispatcher.New(32, time.Minute)
	defer mailboxes.Shutdown(t.Context())
	prepare := func(update telegram.Update) context.Context {
		dispatched = append(dispatched, update.UpdateID)
		return t.Context()
	}
	handle := func(context.Context, telegram.Update) {}
	batches := []struct {
		updates    []telegram.Update
		wantOffset int64
	}{
		{updates: []telegram.Update{{UpdateID: 3}}, wantOffset: 4},
		{updates: []telegram.Update{{UpdateID: 3}, {UpdateID: 1}}, wantOffset: 4},
		{updates: []telegram.Update{{UpdateID: 5}, {UpdateID: 5}, {UpdateID: 6}}, wantOffset: 7},
	}
	for _, batch := range batches {
		offset, err = dispatchNewUpdates(t.Context(), slog.Default(), offset, batch.updates, mailboxes, prepare, handle)
		if err != nil || offset != batch.wantOffset {
			t.Fatalf("dispatchNewUpdates(%v) offset=%d, err=%v, want offset=%d",
				batch.updates, offset, err, batch.wantOffset)
		}
	}
	if !slices.Equal(dispatched, []int64{3, 5, 6}) {
		t.Fatalf("dispatched IDs = %v, want [3 5 6]", dispatched)
	}
}

func TestIsTelegramCommand(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		command string
		want    bool
	}{
		{name: "exact command", text: "/start", command: "/start", want: true},
		{name: "command with bot suffix", text: "/dashboard@yaminotoubot", command: "/dashboard", want: true},
		{name: "command with trailing args", text: "/dashboard please", command: "/dashboard", want: true},
		{name: "different command", text: "/start", command: "/dashboard", want: false},
		{name: "plain text", text: "dashboard", command: "/dashboard", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTelegramCommand(tt.text, tt.command); got != tt.want {
				t.Fatalf("isTelegramCommand(%q, %q) = %v, want %v", tt.text, tt.command, got, tt.want)
			}
		})
	}
}

func TestUpdateMailboxKey(t *testing.T) {
	tests := []struct {
		name   string
		update telegram.Update
		want   string
	}{
		{
			name: "message user id",
			update: telegram.Update{
				UpdateID: 1,
				Message: &telegram.Message{
					Chat: telegram.Chat{ID: 10},
					From: &telegram.User{ID: 42},
				},
			},
			want: "42",
		},
		{
			name: "callback user id",
			update: telegram.Update{
				UpdateID: 2,
				CallbackQuery: &telegram.CallbackQuery{
					From: telegram.User{ID: 77},
				},
			},
			want: "77",
		},
		{
			name: "service message falls back to chat",
			update: telegram.Update{
				UpdateID: 3,
				Message: &telegram.Message{
					Chat: telegram.Chat{ID: 99},
				},
			},
			want: "chat:99",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := updateMailboxKey(tt.update); got != tt.want {
				t.Fatalf("updateMailboxKey() = %q, want %q", got, tt.want)
			}
		})
	}
}
