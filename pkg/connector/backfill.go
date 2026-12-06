// mautrix-bluesky - A Matrix-Bluesky puppeting bridge.
// Copyright (C) 2024 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"slices"
	"time"

	"github.com/bluesky-social/indigo/api/chat"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

var (
	_ bridgev2.BackfillingNetworkAPI           = (*BlueskyClient)(nil)
	_ bridgev2.BackfillingNetworkAPIWithLimits = (*BlueskyClient)(nil)
)

// How many pages to skip at most when looking for messages older than the oldest bridged one
// (a backward backfill that starts without a cursor).
const maxSkipPages = 50

func (b *BlueskyClient) GetBackfillMaxBatchCount(ctx context.Context, portal *bridgev2.Portal, task *database.BackfillTask) int {
	if portal.RoomType == database.RoomTypeDM {
		return b.UserLogin.Bridge.Config.Backfill.Queue.GetOverride("dm")
	}
	return b.UserLogin.Bridge.Config.Backfill.Queue.GetOverride("group_dm")
}

func (b *BlueskyClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	log := zerolog.Ctx(ctx)
	convoID := parsePortalID(params.Portal.ID)
	limit := min(max(int64(params.Count), 1), 100)
	cursor := string(params.Cursor)
	if params.Forward {
		cursor = ""
	}
	var anchor time.Time
	if params.AnchorMessage != nil {
		anchor = params.AnchorMessage.Timestamp
	}

	type parsed struct {
		msg    *chat.ConvoGetMessages_Output_Messages_Elem
		sentAt time.Time
	}
	var kept []parsed
	var nextCursor string
	for page := 0; ; page++ {
		resp, err := chat.ConvoGetMessages(ctx, b.ChatRPC, convoID, cursor, limit)
		if err != nil {
			return nil, err
		}
		nextCursor = ""
		if resp.Cursor != nil {
			nextCursor = *resp.Cursor
		}
		// Newest first.
		for _, msg := range resp.Messages {
			_, sentAt, _, _, err := b.parseMessageDetails(msg.ConvoDefs_MessageView, msg.ConvoDefs_DeletedMessageView)
			if err != nil {
				log.Err(err).Msg("Failed to parse message details")
				continue
			}
			if !anchor.IsZero() {
				if params.Forward && !sentAt.After(anchor) {
					continue
				} else if !params.Forward && !sentAt.Before(anchor) {
					continue
				}
			}
			kept = append(kept, parsed{msg, sentAt})
		}
		// Forward: one page. Backward with a cursor: one page. Backward without a cursor (first
		// batch after messages were bridged live): skip pages until older messages show up.
		if params.Forward || params.Cursor != "" || len(kept) > 0 || nextCursor == "" || page >= maxSkipPages {
			break
		}
		cursor = nextCursor
	}

	slices.Reverse(kept)
	converted := make([]*bridgev2.BackfillMessage, 0, len(kept))
	for _, p := range kept {
		sender, sentAt, msgID, msgData, err := b.parseMessageDetails(p.msg.ConvoDefs_MessageView, p.msg.ConvoDefs_DeletedMessageView)
		if err != nil {
			continue
		}
		data, err := convertMessage(ctx, params.Portal, params.Portal.Bridge.Bot, msgData)
		if err != nil {
			log.Err(err).Msg("Failed to convert message")
			continue
		}
		converted = append(converted, &bridgev2.BackfillMessage{
			ConvertedMessage: data,
			Sender:           sender,
			ID:               makeMessageID(params.Portal.ID, msgID),
			Timestamp:        sentAt,
			StreamOrder:      sentAt.UnixMilli(),
		})
	}
	chatInfo, ok := params.BundledData.(*chat.ConvoDefs_ConvoView)
	return &bridgev2.FetchMessagesResponse{
		Messages: converted,
		Cursor:   networkid.PaginationCursor(nextCursor),
		HasMore:  nextCursor != "",
		Forward:  params.Forward,
		MarkRead: ok && chatInfo != nil && chatInfo.UnreadCount == 0,
	}, nil
}
