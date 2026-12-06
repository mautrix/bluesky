// Emoji reactions, both ways (chat.bsky.convo addReaction / removeReaction, and the
// logAddReaction / logRemoveReaction events), plus the reactions of backfilled messages.

package connector

import (
	"context"
	"fmt"
	"time"

	"github.com/bluesky-social/indigo/api/chat"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
)

var _ bridgev2.ReactionHandlingNetworkAPI = (*BlueskyClient)(nil)

// Bluesky → Matrix: a reaction added or removed.
func (b *BlueskyClient) handleReaction(ctx context.Context, convoID, rev string, msg *chat.ConvoDefs_MessageView, deleted *chat.ConvoDefs_DeletedMessageView, reaction *chat.ConvoDefs_ReactionView, remove bool) {
	if reaction == nil || reaction.Sender == nil || reaction.Value == "" {
		return
	}
	var msgID string
	if msg != nil {
		msgID = msg.Id
	} else if deleted != nil {
		msgID = deleted.Id
	} else {
		return
	}
	sender, err := b.makeEventSender(reaction.Sender.Did)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to parse reaction sender")
		return
	}
	ts, err := syntax.ParseDatetimeTime(reaction.CreatedAt)
	if err != nil || remove {
		ts = time.Now()
	}
	evtType := bridgev2.RemoteEventReaction
	if remove {
		evtType = bridgev2.RemoteEventReactionRemove
	}
	portalID := makePortalID(convoID)
	b.UserLogin.QueueRemoteEvent(&simplevent.Reaction{
		EventMeta: simplevent.EventMeta{
			Type: evtType,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("chat_id", convoID).Str("rev", rev).Str("message_id", msgID).Str("emoji", reaction.Value)
			},
			PortalKey: b.makePortalKey(convoID),
			Sender:    sender,
			Timestamp: ts,
		},
		TargetMessage: makeMessageID(portalID, msgID),
		EmojiID:       networkid.EmojiID(reaction.Value),
		Emoji:         reaction.Value,
	})
}

// The reactions of a message, for backfill.
func (b *BlueskyClient) backfillReactions(ctx context.Context, msg *chat.ConvoDefs_MessageView) []*bridgev2.BackfillReaction {
	if msg == nil || len(msg.Reactions) == 0 {
		return nil
	}
	out := make([]*bridgev2.BackfillReaction, 0, len(msg.Reactions))
	for _, r := range msg.Reactions {
		if r == nil || r.Sender == nil || r.Value == "" {
			continue
		}
		sender, err := b.makeEventSender(r.Sender.Did)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to parse reaction sender")
			continue
		}
		ts, _ := syntax.ParseDatetimeTime(r.CreatedAt)
		out = append(out, &bridgev2.BackfillReaction{
			Timestamp: ts,
			Sender:    sender,
			EmojiID:   networkid.EmojiID(r.Value),
			Emoji:     r.Value,
		})
	}
	return out
}

// Once per start: the reactions of every message already bridged (they were not backfilled before).
func (b *BlueskyClient) syncAllReactions(ctx context.Context) {
	log := zerolog.Ctx(ctx).With().Str("action", "sync reactions").Logger()
	var convoIDs []string
	listCursor := ""
	for page := 0; page < 50; page++ {
		chats, err := chat.ConvoListConvos(ctx, b.ChatRPC, listCursor, 100, "", "")
		if err != nil {
			log.Err(err).Msg("Failed to list conversations to sync reactions")
			return
		}
		for _, c := range chats.Convos {
			convoIDs = append(convoIDs, c.Id)
		}
		if chats.Cursor == nil || *chats.Cursor == "" || len(chats.Convos) == 0 {
			break
		}
		listCursor = *chats.Cursor
	}
	synced := 0
	for _, convoID := range convoIDs {
		portalID := makePortalID(convoID)
		cursor := ""
		for page := 0; page < 20; page++ {
			if ctx.Err() != nil {
				return
			}
			resp, err := chat.ConvoGetMessages(ctx, b.ChatRPC, convoID, cursor, 100)
			if err != nil {
				log.Err(err).Str("chat_id", convoID).Msg("Failed to fetch messages to sync reactions")
				break
			}
			for _, m := range resp.Messages {
				mv := m.ConvoDefs_MessageView
				if mv == nil || len(mv.Reactions) == 0 {
					continue
				}
				users := make(map[networkid.UserID]*bridgev2.ReactionSyncUser)
				for _, r := range b.backfillReactions(ctx, mv) {
					u := users[r.Sender.Sender]
					if u == nil {
						u = &bridgev2.ReactionSyncUser{HasAllReactions: true}
						users[r.Sender.Sender] = u
					}
					u.Reactions = append(u.Reactions, r)
				}
				b.UserLogin.QueueRemoteEvent(&simplevent.ReactionSync{
					EventMeta: simplevent.EventMeta{
						Type:      bridgev2.RemoteEventReactionSync,
						PortalKey: b.makePortalKey(convoID),
						LogContext: func(c zerolog.Context) zerolog.Context {
							return c.Str("chat_id", convoID).Str("message_id", mv.Id)
						},
					},
					TargetMessage: makeMessageID(portalID, mv.Id),
					Reactions:     &bridgev2.ReactionSyncData{Users: users, HasAllUsers: true},
				})
				synced++
			}
			if resp.Cursor == nil || *resp.Cursor == "" || len(resp.Messages) == 0 {
				break
			}
			cursor = *resp.Cursor
		}
	}
	log.Info().Int("messages", synced).Msg("Queued reaction sync for messages with reactions")
}

// Matrix → Bluesky.
func (b *BlueskyClient) PreHandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	key := msg.Content.RelatesTo.Key
	return bridgev2.MatrixReactionPreResponse{
		SenderID: makeUserID2(parseUserLoginID(b.UserLogin.ID)),
		EmojiID:  networkid.EmojiID(key),
		Emoji:    key,
	}, nil
}

func (b *BlueskyClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	_, msgID := parseMessageID(msg.TargetMessage.ID)
	if msgID == "" {
		return nil, fmt.Errorf("unknown target message")
	}
	_, err := chat.ConvoAddReaction(ctx, b.ChatRPC, &chat.ConvoAddReaction_Input{
		ConvoId:   parsePortalID(msg.Portal.ID),
		MessageId: msgID,
		Value:     string(msg.PreHandleResp.EmojiID),
	})
	if err != nil {
		return nil, err
	}
	return &database.Reaction{}, nil
}

func (b *BlueskyClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	_, msgID := parseMessageID(msg.TargetReaction.MessageID)
	if msgID == "" {
		return fmt.Errorf("unknown target message")
	}
	_, err := chat.ConvoRemoveReaction(ctx, b.ChatRPC, &chat.ConvoRemoveReaction_Input{
		ConvoId:   parsePortalID(msg.Portal.ID),
		MessageId: msgID,
		Value:     string(msg.TargetReaction.EmojiID),
	})
	return err
}

func makeUserID2(rawDID string) networkid.UserID {
	uid, _ := makeUserIDFromString(rawDID)
	return uid
}
