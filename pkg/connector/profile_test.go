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
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bluesky-social/indigo/xrpc"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/id"
)

const testDID = "did:plc:testuser"

// fakePDS implements the three repo endpoints UpdateProfile uses.
type fakePDS struct {
	t *testing.T

	lock    sync.Mutex
	record  map[string]json.RawMessage
	cid     string
	cidSeq  int
	puts    []map[string]json.RawMessage
	uploads []string // Content-Type of each upload

	// invalidSwaps is the number of putRecord calls to fail with InvalidSwap.
	invalidSwaps int
	// throttle makes every request fail with 429.
	throttle bool
	// failPut makes putRecord fail with this XRPC error code.
	failPut string
}

func (f *fakePDS) writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "message": code + " (fake)"})
}

func (f *fakePDS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.lock.Lock()
	defer f.lock.Unlock()
	if got := r.Header.Get("Authorization"); got != "Bearer access-token" {
		f.t.Errorf("unexpected Authorization header %q", got)
	}
	if r.Header.Get("Atproto-Proxy") != "" {
		f.t.Errorf("profile requests must go to the PDS, not through a proxy")
	}
	if f.throttle {
		f.writeError(w, http.StatusTooManyRequests, "RateLimitExceeded")
		return
	}
	switch r.URL.Path {
	case "/xrpc/com.atproto.repo.getRecord":
		q := r.URL.Query()
		if q.Get("repo") != testDID || q.Get("collection") != profileCollection || q.Get("rkey") != profileRecordKey {
			f.t.Errorf("unexpected getRecord query %s", r.URL.RawQuery)
		}
		if f.record == nil {
			f.writeError(w, http.StatusBadRequest, "RecordNotFound")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":   "at://" + testDID + "/" + profileCollection + "/self",
			"cid":   f.cid,
			"value": f.record,
		})
	case "/xrpc/com.atproto.repo.uploadBlob":
		data, _ := io.ReadAll(r.Body)
		f.uploads = append(f.uploads, r.Header.Get("Content-Type"))
		_ = json.NewEncoder(w).Encode(map[string]any{"blob": map[string]any{
			"$type":    "blob",
			"ref":      map[string]string{"$link": "bafkreinewavatar"},
			"mimeType": r.Header.Get("Content-Type"),
			"size":     len(data),
		}})
	case "/xrpc/com.atproto.repo.putRecord":
		var input map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			f.t.Fatalf("failed to decode putRecord body: %v", err)
		}
		f.puts = append(f.puts, input)
		if f.failPut != "" {
			f.writeError(w, http.StatusBadRequest, f.failPut)
			return
		}
		if f.invalidSwaps > 0 {
			f.invalidSwaps--
			// Simulate another client having changed the record in between.
			f.bumpCID()
			f.writeError(w, http.StatusBadRequest, "InvalidSwap")
			return
		}
		var record map[string]json.RawMessage
		if err := json.Unmarshal(input["record"], &record); err != nil {
			f.t.Fatalf("failed to decode record: %v", err)
		}
		f.record = record
		f.bumpCID()
		_ = json.NewEncoder(w).Encode(map[string]string{"uri": "at://" + testDID + "/" + profileCollection + "/self", "cid": f.cid})
	default:
		f.t.Errorf("unexpected request to %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakePDS) bumpCID() {
	f.cidSeq++
	f.cid = "bafyreicid" + string(rune('a'+f.cidSeq))
}

func newFakePDS(t *testing.T, record string) (*fakePDS, *xrpc.Client) {
	t.Helper()
	f := &fakePDS{t: t}
	if record != "" {
		if err := json.Unmarshal([]byte(record), &f.record); err != nil {
			t.Fatal(err)
		}
		f.bumpCID()
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, &xrpc.Client{
		Client: srv.Client(),
		Host:   srv.URL,
		Auth:   &xrpc.AuthInfo{AccessJwt: "access-token", Did: testDID, Handle: "test.bsky.social"},
	}
}

const existingProfile = `{
	"$type": "app.bsky.actor.profile",
	"displayName": "Old Name",
	"description": "about me",
	"pronouns": "they/them",
	"website": "https://example.com",
	"avatar": {"$type": "blob", "ref": {"$link": "bafkreioldavatar"}, "mimeType": "image/jpeg", "size": 1234},
	"banner": {"$type": "blob", "ref": {"$link": "bafkreibanner"}, "mimeType": "image/jpeg", "size": 5678},
	"pinnedPost": {"uri": "at://did:plc:testuser/app.bsky.feed.post/abc", "cid": "bafyreipost"},
	"createdAt": "2024-01-01T00:00:00.000Z",
	"x.custom.field": {"nested": [1, 2.5, "three"], "big": 12345678901234567890}
}`

func lastRecord(t *testing.T, f *fakePDS) map[string]json.RawMessage {
	t.Helper()
	if len(f.puts) == 0 {
		t.Fatal("no putRecord call")
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(f.puts[len(f.puts)-1]["record"], &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func assertJSONEqual(t *testing.T, field string, got json.RawMessage, want string) {
	t.Helper()
	var gotVal, wantVal any
	if err := json.Unmarshal(got, &gotVal); err != nil {
		t.Fatalf("%s: invalid JSON %s", field, got)
	}
	_ = json.Unmarshal([]byte(want), &wantVal)
	gotNorm, _ := json.Marshal(gotVal)
	wantNorm, _ := json.Marshal(wantVal)
	if !bytes.Equal(gotNorm, wantNorm) {
		t.Errorf("%s = %s, want %s", field, got, want)
	}
}

func TestUpdateProfileRecord_KeepsOtherFields(t *testing.T) {
	f, x := newFakePDS(t, existingProfile)
	origCID := f.cid
	name := "New Name"
	err := updateProfileRecord(context.Background(), x, testDID, &profilePatch{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.puts) != 1 {
		t.Fatalf("got %d putRecord calls, want 1", len(f.puts))
	}
	put := f.puts[0]
	assertJSONEqual(t, "repo", put["repo"], `"`+testDID+`"`)
	assertJSONEqual(t, "collection", put["collection"], `"app.bsky.actor.profile"`)
	assertJSONEqual(t, "rkey", put["rkey"], `"self"`)
	assertJSONEqual(t, "swapRecord", put["swapRecord"], `"`+origCID+`"`)

	var orig map[string]json.RawMessage
	_ = json.Unmarshal([]byte(existingProfile), &orig)
	record := lastRecord(t, f)
	assertJSONEqual(t, "displayName", record["displayName"], `"New Name"`)
	for key, val := range orig {
		if key == "displayName" {
			continue
		}
		var gotCompact, wantCompact bytes.Buffer
		_ = json.Compact(&gotCompact, record[key])
		_ = json.Compact(&wantCompact, val)
		// Compare bytes, not decoded values, so that number precision loss would be caught too.
		if !bytes.Equal(gotCompact.Bytes(), wantCompact.Bytes()) {
			t.Errorf("field %s changed: got %s, want %s", key, record[key], val)
		}
	}
	if len(record) != len(orig) {
		t.Errorf("record has %d fields, want %d", len(record), len(orig))
	}
}

func TestUpdateProfileRecord_SetAndRemove(t *testing.T) {
	newBlob := json.RawMessage(`{"$type":"blob","ref":{"$link":"bafkreinew"},"mimeType":"image/png","size":42}`)
	empty := ""
	tests := []struct {
		name  string
		patch profilePatch
		check func(t *testing.T, record map[string]json.RawMessage)
	}{{
		name:  "set avatar",
		patch: profilePatch{SetAvatar: true, Avatar: newBlob},
		check: func(t *testing.T, record map[string]json.RawMessage) {
			assertJSONEqual(t, "avatar", record["avatar"], string(newBlob))
			assertJSONEqual(t, "displayName", record["displayName"], `"Old Name"`)
		},
	}, {
		name:  "remove avatar",
		patch: profilePatch{SetAvatar: true},
		check: func(t *testing.T, record map[string]json.RawMessage) {
			if _, ok := record["avatar"]; ok {
				t.Error("avatar still set")
			}
			if _, ok := record["banner"]; !ok {
				t.Error("banner was removed")
			}
		},
	}, {
		name:  "remove name",
		patch: profilePatch{Name: &empty},
		check: func(t *testing.T, record map[string]json.RawMessage) {
			if _, ok := record["displayName"]; ok {
				t.Error("displayName still set")
			}
			if _, ok := record["avatar"]; !ok {
				t.Error("avatar was removed")
			}
		},
	}, {
		name:  "name and avatar",
		patch: profilePatch{Name: ptrTo("Both"), SetAvatar: true, Avatar: newBlob},
		check: func(t *testing.T, record map[string]json.RawMessage) {
			assertJSONEqual(t, "displayName", record["displayName"], `"Both"`)
			assertJSONEqual(t, "avatar", record["avatar"], string(newBlob))
		},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, x := newFakePDS(t, existingProfile)
			if err := updateProfileRecord(context.Background(), x, testDID, &tc.patch); err != nil {
				t.Fatal(err)
			}
			tc.check(t, lastRecord(t, f))
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestUpdateProfileRecord_CreatesMissingRecord(t *testing.T) {
	f, x := newFakePDS(t, "")
	name := "First Name"
	if err := updateProfileRecord(context.Background(), x, testDID, &profilePatch{Name: &name}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.puts[0]["swapRecord"]; ok {
		t.Errorf("swapRecord sent for a new record: %s", f.puts[0]["swapRecord"])
	}
	record := lastRecord(t, f)
	assertJSONEqual(t, "$type", record["$type"], `"app.bsky.actor.profile"`)
	assertJSONEqual(t, "displayName", record["displayName"], `"First Name"`)
	var createdAt string
	if err := json.Unmarshal(record["createdAt"], &createdAt); err != nil || !strings.HasSuffix(createdAt, "Z") {
		t.Errorf("bad createdAt %s", record["createdAt"])
	}
}

func TestUpdateProfileRecord_RetriesOnInvalidSwap(t *testing.T) {
	f, x := newFakePDS(t, existingProfile)
	f.invalidSwaps = 1
	name := "Retried"
	if err := updateProfileRecord(context.Background(), x, testDID, &profilePatch{Name: &name}); err != nil {
		t.Fatal(err)
	}
	if len(f.puts) != 2 {
		t.Fatalf("got %d putRecord calls, want 2", len(f.puts))
	}
	var firstSwap, secondSwap string
	_ = json.Unmarshal(f.puts[0]["swapRecord"], &firstSwap)
	_ = json.Unmarshal(f.puts[1]["swapRecord"], &secondSwap)
	if firstSwap == secondSwap {
		t.Errorf("retry didn't re-read the record (swapRecord %s both times)", firstSwap)
	}
	assertJSONEqual(t, "displayName", f.record["displayName"], `"Retried"`)
}

func TestUpdateProfileRecord_GivesUpAfterSecondInvalidSwap(t *testing.T) {
	f, x := newFakePDS(t, existingProfile)
	f.invalidSwaps = 2
	name := "Never"
	err := updateProfileRecord(context.Background(), x, testDID, &profilePatch{Name: &name})
	if xrpcErrorCode(err) != "InvalidSwap" {
		t.Fatalf("got error %v, want InvalidSwap", err)
	}
	if len(f.puts) != 2 {
		t.Errorf("got %d putRecord calls, want 2", len(f.puts))
	}
}

func TestUploadBlob(t *testing.T) {
	f, x := newFakePDS(t, "")
	blob, err := uploadBlob(context.Background(), x, []byte("fake jpeg"), "image/jpeg")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.uploads) != 1 || f.uploads[0] != "image/jpeg" {
		t.Errorf("uploads = %v, want one image/jpeg", f.uploads)
	}
	assertJSONEqual(t, "blob", blob, `{"$type":"blob","ref":{"$link":"bafkreinewavatar"},"mimeType":"image/jpeg","size":9}`)
}

func respErrCode(err error) string {
	if re, ok := errors.AsType[bridgev2.RespError](err); ok {
		return re.ErrCode
	}
	return ""
}

func TestWrapProfileError(t *testing.T) {
	t.Run("throttled", func(t *testing.T) {
		f, x := newFakePDS(t, existingProfile)
		f.throttle = true
		err := updateProfileRecord(context.Background(), x, testDID, &profilePatch{Name: ptrTo("x")})
		if got := respErrCode(wrapProfileError("failed", err)); got != mautrix.MLimitExceeded.ErrCode {
			t.Errorf("got %q, want M_LIMIT_EXCEEDED (err: %v)", got, err)
		}
	})
	for code, want := range map[string]string{
		"InvalidRecord": mautrix.MInvalidParam.ErrCode,
		"BlobTooLarge":  mautrix.MTooLarge.ErrCode,
		"InternalError": "",
	} {
		t.Run(code, func(t *testing.T) {
			f, x := newFakePDS(t, existingProfile)
			f.failPut = code
			err := wrapProfileError("failed", updateProfileRecord(context.Background(), x, testDID, &profilePatch{Name: ptrTo("x")}))
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := respErrCode(err); got != want {
				t.Errorf("got %q, want %q (err: %v)", got, want, err)
			}
		})
	}
}

func TestUpdateProfile_RejectsLongName(t *testing.T) {
	_, x := newFakePDS(t, existingProfile)
	b := &BlueskyClient{XRPC: x}
	err := b.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{Name: ptrTo(strings.Repeat("a", maxDisplaynameBytes+1))})
	if got := respErrCode(err); got != mautrix.MInvalidParam.ErrCode {
		t.Errorf("got %q (%v), want M_INVALID_PARAM", got, err)
	}
}

func TestUpdateProfile_NotLoggedIn(t *testing.T) {
	b := &BlueskyClient{XRPC: &xrpc.Client{}}
	avatar := id.ContentURIString("")
	if err := b.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{Avatar: &avatar}); !errors.Is(err, bridgev2.ErrNotLoggedIn) {
		t.Errorf("got %v, want ErrNotLoggedIn", err)
	}
}

func TestCapabilitiesAdvertiseProfileUpdate(t *testing.T) {
	if !(&BlueskyConnector{}).GetCapabilities().Provisioning.ProfileUpdate {
		t.Error("profile_update capability not set")
	}
}

// --- image preparation ---

func encodeImage(t *testing.T, img image.Image, format string) []byte {
	t.Helper()
	var buf bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&buf, img)
	case "jpeg":
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
	case "gif":
		err = gif.Encode(&buf, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func solidImage(w, h int, c color.Color) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, c)
		}
	}
	return img
}

// noiseImage doesn't compress, so it's large as PNG.
func noiseImage(w, h int) *image.RGBA {
	rng := rand.New(rand.NewPCG(1, 2))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = uint8(rng.UintN(256))
	}
	return img
}

func decodeJPEG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("output isn't a JPEG: %v", err)
	}
	return img
}

func TestPrepareAvatar_PassesSmallPNGAndJPEGThrough(t *testing.T) {
	for _, format := range []string{"png", "jpeg"} {
		input := encodeImage(t, solidImage(400, 400, color.RGBA{R: 200, A: 255}), format)
		out, mimeType, err := prepareAvatar(input)
		if err != nil {
			t.Fatal(err)
		}
		if mimeType != "image/"+format || !bytes.Equal(out, input) {
			t.Errorf("%s: got %s (%d bytes), want unchanged input", format, mimeType, len(out))
		}
	}
}

func TestPrepareAvatar_ShrinksLargePNG(t *testing.T) {
	input := encodeImage(t, noiseImage(1600, 1200), "png")
	if len(input) <= maxAvatarBytes {
		t.Fatalf("test image too small: %d bytes", len(input))
	}
	out, mimeType, err := prepareAvatar(input)
	if err != nil {
		t.Fatal(err)
	}
	if mimeType != "image/jpeg" || len(out) > maxAvatarBytes {
		t.Fatalf("got %s with %d bytes", mimeType, len(out))
	}
	bounds := decodeJPEG(t, out).Bounds()
	if bounds.Dx() > maxAvatarSide || bounds.Dy() > maxAvatarSide {
		t.Errorf("output is %dx%d, larger than %d", bounds.Dx(), bounds.Dy(), maxAvatarSide)
	}
	if got := float64(bounds.Dx()) / float64(bounds.Dy()); got < 1.32 || got > 1.34 {
		t.Errorf("aspect ratio %.2f not kept (want 1.33)", got)
	}
}

func TestPrepareAvatar_ConvertsGIF(t *testing.T) {
	input := encodeImage(t, solidImage(64, 64, color.RGBA{B: 255, A: 255}), "gif")
	out, mimeType, err := prepareAvatar(input)
	if err != nil {
		t.Fatal(err)
	}
	if mimeType != "image/jpeg" {
		t.Fatalf("got %s, want image/jpeg", mimeType)
	}
	if b := decodeJPEG(t, out).Bounds(); b.Dx() != 64 || b.Dy() != 64 {
		t.Errorf("small image was resized to %dx%d", b.Dx(), b.Dy())
	}
}

// A 1×1 lossless WebP.
const tinyWebP = "UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA=="

func TestPrepareAvatar_ConvertsWebP(t *testing.T) {
	input, _ := base64.StdEncoding.DecodeString(tinyWebP)
	out, mimeType, err := prepareAvatar(input)
	if err != nil {
		t.Fatal(err)
	}
	if mimeType != "image/jpeg" {
		t.Fatalf("got %s, want image/jpeg", mimeType)
	}
	decodeJPEG(t, out)
}

func TestPrepareAvatar_RejectsNonImage(t *testing.T) {
	_, _, err := prepareAvatar([]byte("definitely not an image"))
	if got := respErrCode(err); got != mautrix.MInvalidParam.ErrCode {
		t.Errorf("got %q (%v), want M_INVALID_PARAM", got, err)
	}
}

func TestScaleOntoWhite_FlattensTransparency(t *testing.T) {
	img := solidImage(10, 10, color.Transparent)
	img.Set(5, 5, color.RGBA{R: 255, A: 255})
	scaled := scaleOntoWhite(img, 100)
	if r, g, b, _ := scaled.At(0, 0).RGBA(); r>>8 != 255 || g>>8 != 255 || b>>8 != 255 {
		t.Errorf("transparent pixel became %d,%d,%d, want white", r>>8, g>>8, b>>8)
	}
	if b := scaled.Bounds(); b.Dx() != 10 || b.Dy() != 10 {
		t.Errorf("image smaller than the limit was resized to %dx%d", b.Dx(), b.Dy())
	}
}

func TestScaleOntoWhite_FitsTallImage(t *testing.T) {
	scaled := scaleOntoWhite(solidImage(300, 1200, color.Black), 1000)
	if b := scaled.Bounds(); b.Dx() != 250 || b.Dy() != 1000 {
		t.Errorf("got %dx%d, want 250x1000", b.Dx(), b.Dy())
	}
}

func TestPrepareAvatar_RefusesHugeDimensions(t *testing.T) {
	// A tiny PNG whose header claims 20000×20000 pixels.
	input := encodeImage(t, noiseImage(1, 1), "png")
	input = append(input, make([]byte, maxAvatarBytes)...) // over the size limit, so it isn't passed through
	binary.BigEndian.PutUint32(input[16:20], 20000)
	binary.BigEndian.PutUint32(input[20:24], 20000)
	binary.BigEndian.PutUint32(input[29:33], crc32.ChecksumIEEE(input[12:29]))
	_, _, err := prepareAvatar(input)
	if got := respErrCode(err); got != mautrix.MTooLarge.ErrCode {
		t.Errorf("got %q (%v), want M_TOO_LARGE", got, err)
	}
}
