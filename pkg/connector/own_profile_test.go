package connector

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/id"

	"github.com/beeper/line/pkg/line"
)

type fakeProfileWriter struct {
	media      map[id.ContentURIString][]byte
	nameErr    error
	pictureErr error
	calls      []string
	name       string
	picture    []byte
}

func (f *fakeProfileWriter) writer() lineProfileWriter {
	return lineProfileWriter{
		download: func(_ context.Context, uri id.ContentURIString) ([]byte, error) {
			f.calls = append(f.calls, "download")
			data, ok := f.media[uri]
			if !ok {
				return nil, errors.New("media not found")
			}
			return data, nil
		},
		setName: func(_ context.Context, name string) error {
			f.calls = append(f.calls, "name")
			f.name = name
			return f.nameErr
		},
		setPicture: func(_ context.Context, data []byte) error {
			f.calls = append(f.calls, "picture")
			f.picture = data
			return f.pictureErr
		},
	}
}

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.NRGBA{R: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func ptrTo[T any](v T) *T { return &v }

func wantRespError(t *testing.T, err error, code string) {
	t.Helper()
	var respErr bridgev2.RespError
	if !errors.As(err, &respErr) {
		t.Fatalf("err = %v, want a RespError", err)
	}
	if respErr.ErrCode != code {
		t.Fatalf("errcode = %s, want %s (%v)", respErr.ErrCode, code, err)
	}
}

func TestCapabilitiesAdvertiseProfileUpdate(t *testing.T) {
	if !(&LineConnector{}).GetCapabilities().Provisioning.ProfileUpdate {
		t.Fatal("ProfileUpdate capability is not advertised")
	}
}

func TestUpdateProfileUploadsConvertedPicture(t *testing.T) {
	const uri id.ContentURIString = "mxc://example.org/avatar"
	fake := &fakeProfileWriter{media: map[id.ContentURIString][]byte{uri: testPNG(t, 2000, 1000)}}

	err := applyLineProfileUpdate(context.Background(), &bridgev2.ProfileUpdateParams{Avatar: ptrTo(uri)}, fake.writer())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fake.calls, ",") != "download,picture" {
		t.Fatalf("calls = %v", fake.calls)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(fake.picture))
	if err != nil {
		t.Fatalf("uploaded picture is not a JPEG: %v", err)
	}
	if cfg.Width != 1280 || cfg.Height != 640 {
		t.Fatalf("uploaded picture is %dx%d, want 1280x640", cfg.Width, cfg.Height)
	}
}

func TestUpdateProfileSetsTrimmedName(t *testing.T) {
	fake := &fakeProfileWriter{}
	err := applyLineProfileUpdate(context.Background(), &bridgev2.ProfileUpdateParams{Name: ptrTo("  Ada  ")}, fake.writer())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fake.calls, ",") != "name" || fake.name != "Ada" {
		t.Fatalf("calls = %v, name = %q", fake.calls, fake.name)
	}
}

func TestUpdateProfileNameAndPictureConvertsBeforeChangingLINE(t *testing.T) {
	const uri id.ContentURIString = "mxc://example.org/avatar"
	fake := &fakeProfileWriter{media: map[id.ContentURIString][]byte{uri: testPNG(t, 10, 10)}}
	err := applyLineProfileUpdate(context.Background(), &bridgev2.ProfileUpdateParams{Name: ptrTo("Ada"), Avatar: ptrTo(uri)}, fake.writer())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fake.calls, ",") != "download,name,picture" {
		t.Fatalf("calls = %v", fake.calls)
	}
}

func TestUpdateProfileRejectsBadInputWithoutCallingLINE(t *testing.T) {
	const uri id.ContentURIString = "mxc://example.org/not-an-image"
	tests := []struct {
		name   string
		params *bridgev2.ProfileUpdateParams
		code   string
	}{
		{"nil params", nil, mautrix.MInvalidParam.ErrCode},
		{"nothing to change", &bridgev2.ProfileUpdateParams{}, mautrix.MInvalidParam.ErrCode},
		{"blank name", &bridgev2.ProfileUpdateParams{Name: ptrTo("   ")}, mautrix.MInvalidParam.ErrCode},
		{"name too long", &bridgev2.ProfileUpdateParams{Name: ptrTo(strings.Repeat("あ", 21))}, mautrix.MInvalidParam.ErrCode},
		{"picture removal", &bridgev2.ProfileUpdateParams{Avatar: ptrTo(id.ContentURIString(""))}, mautrix.MUnrecognized.ErrCode},
		{"not an mxc uri", &bridgev2.ProfileUpdateParams{Avatar: ptrTo(id.ContentURIString("https://example.org/a.png"))}, mautrix.MInvalidParam.ErrCode},
		{"not an image", &bridgev2.ProfileUpdateParams{Name: ptrTo("Ada"), Avatar: ptrTo(uri)}, mautrix.MInvalidParam.ErrCode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeProfileWriter{media: map[id.ContentURIString][]byte{uri: []byte("plain text")}}
			err := applyLineProfileUpdate(context.Background(), tt.params, fake.writer())
			wantRespError(t, err, tt.code)
			for _, call := range fake.calls {
				if call != "download" {
					t.Fatalf("LINE was called (%v) for rejected input", fake.calls)
				}
			}
		})
	}
}

func TestUpdateProfileAllowsTwentyCharacterName(t *testing.T) {
	fake := &fakeProfileWriter{}
	name := strings.Repeat("あ", maxLineDisplayNameLength)
	if err := applyLineProfileUpdate(context.Background(), &bridgev2.ProfileUpdateParams{Name: &name}, fake.writer()); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateProfileMapsLINEErrors(t *testing.T) {
	const uri id.ContentURIString = "mxc://example.org/avatar"
	fake := &fakeProfileWriter{
		media:      map[id.ContentURIString][]byte{uri: testPNG(t, 10, 10)},
		pictureErr: errLineSessionInvalidated,
	}
	err := applyLineProfileUpdate(context.Background(), &bridgev2.ProfileUpdateParams{Avatar: ptrTo(uri)}, fake.writer())
	wantRespError(t, err, mautrix.MForbidden.ErrCode)
	if !errors.Is(err, errLineSessionInvalidated) {
		t.Fatalf("original error lost: %v", err)
	}
}

func TestUpdateProfileStopsAfterFailedName(t *testing.T) {
	const uri id.ContentURIString = "mxc://example.org/avatar"
	fake := &fakeProfileWriter{
		media:   map[id.ContentURIString][]byte{uri: testPNG(t, 10, 10)},
		nameErr: &line.HTTPError{StatusCode: 429},
	}
	err := applyLineProfileUpdate(context.Background(), &bridgev2.ProfileUpdateParams{Name: ptrTo("Ada"), Avatar: ptrTo(uri)}, fake.writer())
	wantRespError(t, err, mautrix.MLimitExceeded.ErrCode)
	if strings.Join(fake.calls, ",") != "download,name" {
		t.Fatalf("calls = %v, want no picture upload after a failed name change", fake.calls)
	}
}
