//go:build testdouble

package mtproto_test

import (
	"context"
	"testing"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestSyntheticUserBackendPR6CommentsPollAndReactions(t *testing.T) {
	ctx := context.Background()
	b := mtproto.NewSyntheticUserBackend(987654321, nil)

	var lastRx []contract.MessageReaction
	var lastPoll mtproto.PollUpdate
	b.SetCallbacks(mtproto.UpdateCallbacks{
		OnReactionsUpdated: func(_ context.Context, _ string, _ int64, reactions []contract.MessageReaction, _ bool) error {
			lastRx = reactions
			return nil
		},
		OnPollUpdated: func(_ context.Context, upd mtproto.PollUpdate) error {
			lastPoll = upd
			return nil
		},
	})

	if _, err := b.SyncDialogs(ctx, 100); err != nil {
		t.Fatalf("SyncDialogs: %v", err)
	}

	// 1. FetchPostComments paginates bidirectionally in linked discussion group -1001987654322.
	p1, err := b.FetchPostComments(ctx, "-1001987654321", 301, 0, 0, 2)
	if err != nil {
		t.Fatalf("FetchPostComments page 1: %v", err)
	}
	if p1.DiscussionSessionID != "-1001987654322" || p1.DiscussionRootMsgID != 800 || len(p1.Comments) != 2 || !p1.HasMoreBefore || p1.HasMoreAfter {
		t.Fatalf("unexpected page 1: %+v", p1)
	}
	p2, err := b.FetchPostComments(ctx, "-1001987654321", 301, p1.NextOffsetID, 0, 2)
	if err != nil {
		t.Fatalf("FetchPostComments page 2: %v", err)
	}
	if len(p2.Comments) != 1 || p2.HasMoreBefore || !p2.HasMoreAfter {
		t.Fatalf("unexpected page 2: %+v", p2)
	}
	pFwd, err := b.FetchPostComments(ctx, "-1001987654321", 301, 0, p2.AfterOffsetID, 2)
	if err != nil {
		t.Fatalf("FetchPostComments forward: %v", err)
	}
	if len(pFwd.Comments) != 2 || pFwd.HasMoreAfter || !pFwd.HasMoreBefore || pFwd.Comments[0].Message.MsgID != 802 || pFwd.Comments[1].Message.MsgID != 803 {
		t.Fatalf("unexpected forward page: %+v", pFwd)
	}

	// Sending a reply to discussion root 800 makes it appear in subsequent FetchPostComments.
	discPeer, _ := tgid.ParseSessionID("-1001987654322")
	if _, err := b.SendText(ctx, mtproto.SendTextRequest{
		Peer:         discPeer,
		ReplyToMsgID: 800,
		Text:         "New synthetic comment",
	}); err != nil {
		t.Fatalf("SendText comment: %v", err)
	}
	pAfter, err := b.FetchPostComments(ctx, "-1001987654321", 301, 0, 0, 10)
	if err != nil || pAfter.TotalCount != 4 {
		t.Fatalf("FetchPostComments after send = (%+v, %v), want TotalCount=4", pAfter, err)
	}

	// 2. VotePoll casts & retracts votes and notifies OnPollUpdated.
	voted, err := b.VotePoll(ctx, "10001", 103, []string{"1"})
	if err != nil || voted.TotalVoters != 2 || !voted.Options[1].Chosen || lastPoll.PollID != "9001" {
		t.Fatalf("VotePoll cast = (%+v, %v, lastPoll=%+v)", voted, err, lastPoll)
	}
	retracted, err := b.VotePoll(ctx, "10001", 103, []string{})
	if err != nil || retracted.TotalVoters != 1 || retracted.Options[1].Chosen {
		t.Fatalf("VotePoll retract = (%+v, %v)", retracted, err)
	}

	// 3. SendReaction toggles and notifies OnReactionsUpdated.
	dmPeer, _ := tgid.ParseSessionID("10001")
	if err := b.SendReaction(ctx, dmPeer, 102, "🔥", 0, false); err != nil {
		t.Fatalf("SendReaction add: %v", err)
	}
	if len(lastRx) != 1 || lastRx[0].Emoji != "🔥" || !lastRx[0].Chosen {
		t.Fatalf("expected added reaction callback, got %+v", lastRx)
	}
	if err := b.SendReaction(ctx, dmPeer, 102, "🔥", 0, true); err != nil {
		t.Fatalf("SendReaction remove: %v", err)
	}
	if len(lastRx) != 0 {
		t.Fatalf("expected empty reactions after remove, got %+v", lastRx)
	}

	// 4. SyntheticUserBackend provides bot commands for synthetic bot chat 10003, supergroup -1001234567890, and real coverage timestamps.
	botPeer, _ := tgid.ParseSessionID("10003")
	cmds, err := b.FetchBotCommands(ctx, botPeer)
	if err != nil || len(cmds) < 3 || cmds[0].Command != "deploy" {
		t.Fatalf("FetchBotCommands(10003) = (%+v, %v), want >=3 commands starting with deploy", cmds, err)
	}
	sgPeer, _ := tgid.ParseSessionID("-1001234567890")
	sgCmds, err := b.FetchBotCommands(ctx, sgPeer)
	if err != nil || len(sgCmds) < 2 || sgCmds[0].BotUsername != "helper_bot" {
		t.Fatalf("FetchBotCommands(-1001234567890) = (%+v, %v), want >=2 commands with BotUsername=helper_bot", sgCmds, err)
	}
	dlgs, err := b.SyncDialogs(ctx, 100)
	if err != nil {
		t.Fatalf("SyncDialogs check coverage: %v", err)
	}
	for _, conv := range dlgs.Conversations {
		if conv.OldestMessageTimeMS <= 0 {
			t.Fatalf("conversation %s missing OldestMessageTimeMS", conv.SessionID)
		}
	}
}
