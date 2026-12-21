// mautrix-bluesky - A Matrix-Bluesky puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"strings"
	"time"

	"github.com/bluesky-social/indigo/xrpc"
	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

var _ bridgev2.ProfileUpdatingNetworkAPI = (*BlueskyClient)(nil)

const (
	profileCollection = "app.bsky.actor.profile"
	profileRecordKey  = "self"

	// Limits from the app.bsky.actor.profile lexicon.
	maxAvatarBytes      = 1_000_000
	maxDisplaynameBytes = 640
	// Bluesky shows avatars at most at this size, so larger images only waste bytes.
	maxAvatarSide = 1000
	minAvatarSide = 200
	// Larger images are refused before decoding, as decoding allocates 4 bytes per pixel.
	maxAvatarPixels = 64_000_000
)

var avatarJPEGQualities = []int{90, 80, 70}

// profileRecord is the raw app.bsky.actor.profile record. It's kept as raw JSON values
// so that fields this bridge doesn't know about survive a read-modify-write.
type profileRecord map[string]json.RawMessage

// profilePatch describes a change to the profile record.
type profilePatch struct {
	// Name is the new display name. nil means unchanged, empty means removed.
	Name *string
	// SetAvatar is true if the avatar should be changed. Avatar is the uploaded blob,
	// or nil if the avatar should be removed.
	SetAvatar bool
	Avatar    json.RawMessage
}

func (b *BlueskyClient) UpdateProfile(ctx context.Context, params *bridgev2.ProfileUpdateParams) error {
	if !b.IsLoggedIn() {
		return bridgev2.ErrNotLoggedIn
	}
	var patch profilePatch
	if params.Name != nil {
		name := strings.TrimSpace(*params.Name)
		if len(name) > maxDisplaynameBytes {
			return bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Display name is too long"))
		}
		patch.Name = &name
	}
	if params.Avatar != nil {
		patch.SetAvatar = true
		if *params.Avatar != "" {
			data, err := b.Main.Bridge.Bot.DownloadMedia(ctx, *params.Avatar, nil)
			if err != nil {
				return fmt.Errorf("failed to download avatar: %w", err)
			}
			data, mimeType, err := prepareAvatar(data)
			if err != nil {
				return err
			}
			patch.Avatar, err = uploadBlob(ctx, b.XRPC, data, mimeType)
			if err != nil {
				return wrapProfileError("failed to upload avatar", err)
			}
		}
	}
	if err := updateProfileRecord(ctx, b.XRPC, b.XRPC.Auth.Did, &patch); err != nil {
		return wrapProfileError("failed to update profile", err)
	}
	b.updateOwnGhost(ctx, params)
	return nil
}

// updateOwnGhost mirrors the change into the user's own ghost and the login's remote profile,
// as Bluesky doesn't send profile change events and the app view may take a while to update.
func (b *BlueskyClient) updateOwnGhost(ctx context.Context, params *bridgev2.ProfileUpdateParams) {
	log := zerolog.Ctx(ctx)
	ownDID := b.XRPC.Auth.Did
	info := &bridgev2.UserInfo{}
	if params.Name != nil {
		name := strings.TrimSpace(*params.Name)
		info.Name = ptr.Ptr(b.Main.Config.FormatDisplayname(name, b.XRPC.Auth.Handle, ownDID))
		b.UserLogin.RemoteProfile.Name = name
		if name == "" {
			b.UserLogin.RemoteProfile.Name = b.XRPC.Auth.Handle
		}
	}
	if params.Avatar != nil {
		info.Avatar = &bridgev2.Avatar{
			ID:     networkid.AvatarID(*params.Avatar),
			MXC:    *params.Avatar,
			Remove: *params.Avatar == "",
		}
		b.UserLogin.RemoteProfile.Avatar = *params.Avatar
	}
	userID, err := makeUserIDFromString(ownDID)
	if err != nil {
		log.Err(err).Msg("Failed to parse own DID after profile update")
	} else if ghost, err := b.Main.Bridge.GetGhostByID(ctx, userID); err != nil {
		log.Err(err).Msg("Failed to get own ghost after profile update")
	} else {
		ghost.UpdateInfo(ctx, info)
	}
	if err = b.UserLogin.Save(ctx); err != nil {
		log.Err(err).Msg("Failed to save remote profile after profile update")
	}
}

// prepareAvatar makes sure the image is a PNG or JPEG within Bluesky's size limit,
// re-encoding it as a JPEG if it isn't.
func prepareAvatar(data []byte) ([]byte, string, error) {
	mimeType := http.DetectContentType(data)
	if (mimeType == "image/jpeg" || mimeType == "image/png") && len(data) <= maxAvatarBytes {
		return data, mimeType, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Unsupported avatar image (%s): %v", mimeType, err))
	} else if cfg.Width*cfg.Height > maxAvatarPixels {
		return nil, "", bridgev2.RespError(mautrix.MTooLarge.WithMessage("Avatar image dimensions are too large"))
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Unsupported avatar image (%s): %v", mimeType, err))
	}
	var buf bytes.Buffer
	for side := maxAvatarSide; side >= minAvatarSide; side = side * 3 / 4 {
		scaled := scaleOntoWhite(img, side)
		for _, quality := range avatarJPEGQualities {
			buf.Reset()
			if err = jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: quality}); err != nil {
				return nil, "", fmt.Errorf("failed to encode avatar: %w", err)
			}
			if buf.Len() <= maxAvatarBytes {
				return buf.Bytes(), "image/jpeg", nil
			}
		}
	}
	return nil, "", bridgev2.RespError(mautrix.MTooLarge.WithMessage("Avatar image is too large"))
}

// scaleOntoWhite fits the image into a maxSide×maxSide square and flattens transparency onto white,
// since JPEG has no alpha channel.
func scaleOntoWhite(img image.Image, maxSide int) image.Image {
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width > maxSide || height > maxSide {
		if width >= height {
			height = max(1, height*maxSide/width)
			width = maxSide
		} else {
			width = max(1, width*maxSide/height)
			height = maxSide
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, bounds, draw.Over, nil)
	return dst
}

func uploadBlob(ctx context.Context, x *xrpc.Client, data []byte, mimeType string) (json.RawMessage, error) {
	var out struct {
		Blob json.RawMessage `json:"blob"`
	}
	err := x.LexDo(ctx, xrpc.Procedure, mimeType, "com.atproto.repo.uploadBlob", nil, bytes.NewReader(data), &out)
	if err != nil {
		return nil, err
	} else if len(out.Blob) == 0 {
		return nil, fmt.Errorf("upload response didn't contain a blob")
	}
	return out.Blob, nil
}

// updateProfileRecord applies the patch to the profile record with a compare-and-swap,
// retrying once if someone else changed the record in between.
func updateProfileRecord(ctx context.Context, x *xrpc.Client, did string, patch *profilePatch) error {
	const attempts = 2
	for i := 1; ; i++ {
		record, cid, err := getProfileRecord(ctx, x, did)
		if err != nil {
			return err
		}
		if err = patch.apply(record); err != nil {
			return err
		}
		err = putProfileRecord(ctx, x, did, record, cid)
		if err == nil || i >= attempts || xrpcErrorCode(err) != "InvalidSwap" {
			return err
		}
		zerolog.Ctx(ctx).Debug().Msg("Profile record changed concurrently, retrying update")
	}
}

func getProfileRecord(ctx context.Context, x *xrpc.Client, did string) (profileRecord, *string, error) {
	var out struct {
		CID   *string       `json:"cid"`
		Value profileRecord `json:"value"`
	}
	err := x.LexDo(ctx, xrpc.Query, "", "com.atproto.repo.getRecord", map[string]any{
		"repo":       did,
		"collection": profileCollection,
		"rkey":       profileRecordKey,
	}, nil, &out)
	if xrpcErrorCode(err) == "RecordNotFound" {
		createdAt, _ := json.Marshal(time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		return profileRecord{
			"$type":     json.RawMessage(`"` + profileCollection + `"`),
			"createdAt": createdAt,
		}, nil, nil
	} else if err != nil {
		return nil, nil, err
	} else if out.Value == nil {
		return nil, nil, fmt.Errorf("profile record response didn't contain a value")
	}
	return out.Value, out.CID, nil
}

func putProfileRecord(ctx context.Context, x *xrpc.Client, did string, record profileRecord, swapCID *string) error {
	input := struct {
		Repo       string        `json:"repo"`
		Collection string        `json:"collection"`
		RecordKey  string        `json:"rkey"`
		Record     profileRecord `json:"record"`
		SwapRecord *string       `json:"swapRecord,omitempty"`
	}{did, profileCollection, profileRecordKey, record, swapCID}
	return x.LexDo(ctx, xrpc.Procedure, "application/json", "com.atproto.repo.putRecord", nil, input, nil)
}

func (p *profilePatch) apply(record profileRecord) error {
	if p.Name != nil {
		if *p.Name == "" {
			delete(record, "displayName")
		} else {
			encoded, err := json.Marshal(*p.Name)
			if err != nil {
				return err
			}
			record["displayName"] = encoded
		}
	}
	if p.SetAvatar {
		if p.Avatar == nil {
			delete(record, "avatar")
		} else {
			record["avatar"] = p.Avatar
		}
	}
	return nil
}

func xrpcErrorCode(err error) string {
	if xe, ok := errors.AsType[*xrpc.XRPCError](err); ok {
		return xe.ErrStr
	}
	return ""
}

// wrapProfileError turns errors the user can act on into ones the provisioning API reports properly.
func wrapProfileError(msg string, err error) error {
	if _, ok := errors.AsType[bridgev2.RespError](err); ok {
		return err
	}
	if xe, ok := errors.AsType[*xrpc.Error](err); ok && xe.IsThrottled() {
		return bridgev2.RespError(mautrix.MLimitExceeded.WithMessage("Bluesky is rate limiting profile changes, try again later"))
	}
	switch code := xrpcErrorCode(err); code {
	case "BlobTooLarge", "PayloadTooLarge":
		return bridgev2.RespError(mautrix.MTooLarge.WithMessage("Bluesky rejected the avatar as too large"))
	case "InvalidRecord":
		return bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Bluesky rejected the profile: %v", err))
	}
	return fmt.Errorf("%s: %w", msg, err)
}
