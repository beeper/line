package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/beeper/line/pkg/line"
)

const (
	lineProfileCDNHost                 = "profile.line-scdn.net"
	lineProfileCDNBaseURL              = "https://" + lineProfileCDNHost
	defaultCDNHTTPTimeout              = 10 * time.Second
	avatarDownloadConcurrency          = 8
	connectorAvatarDownloadConcurrency = 24
)

var (
	errAvatarNotFound       = errors.New("LINE avatar not found")
	errUnsupportedAvatarURL = errors.New("unsupported LINE avatar URL")
)

type avatarTargetKind string

const (
	avatarTargetCDN      avatarTargetKind = "cdn"
	avatarTargetGroupOBS avatarTargetKind = "group_obs"
	avatarTargetOBSURL   avatarTargetKind = "obs_url"
)

type avatarTarget struct {
	kind     avatarTargetKind
	url      string
	chatMid  string
	cacheKey string
	err      error
}

func newCDNHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   defaultCDNHTTPTimeout,
		Transport: http.DefaultTransport.(*http.Transport).Clone(),
	}
}

func (lc *LineClient) connector() *LineConnector {
	if lc == nil || lc.UserLogin == nil || lc.UserLogin.Bridge == nil {
		return nil
	}
	conn, _ := lc.UserLogin.Bridge.Network.(*LineConnector)
	return conn
}

func (lc *LineClient) loginCacheScope() string {
	if lc != nil && lc.UserLogin != nil && lc.UserLogin.UserLogin != nil && lc.UserLogin.ID != "" {
		return string(lc.UserLogin.ID)
	}
	if lc != nil {
		return lc.Mid
	}
	return ""
}

func (lc *LineClient) obsGroupAvatarPrefix(chatMid string) string {
	return fmt.Sprintf("obs:%s:g:%s:", lc.loginCacheScope(), chatMid)
}

func (lc *LineClient) obsGroupAvatarCacheKey(chatMid, picturePath string) string {
	return lc.obsGroupAvatarPrefix(chatMid) + picturePath
}

func (lc *LineClient) obsURLAvatarCacheKey(canonicalURL string) string {
	return fmt.Sprintf("obs:%s:u:%s", lc.loginCacheScope(), canonicalURL)
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasDotDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func hasSubdomainSuffix(host, suffix string) bool {
	return strings.HasSuffix(host, suffix) && len(host) > len(suffix) && host[len(host)-len(suffix)-1] != '.'
}

func isAllowedPublicAvatarHost(host string) bool {
	h := strings.ToLower(host)
	if h == "" || strings.HasSuffix(h, ".") || strings.Contains(h, "..") {
		return false
	}
	return hasSubdomainSuffix(h, ".line-scdn.net") || hasSubdomainSuffix(h, ".line-cdn.net")
}

func isAllowedPublicAvatarURL(u *url.URL) bool {
	if u == nil || u.User != nil || u.Path == "" || u.Path == "/" || hasDotDotSegment(u.Path) {
		return false
	}
	raw := u.String()
	if hasControlChar(raw) || strings.ContainsAny(raw, "\\ ") {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return isAllowedPublicAvatarHost(u.Hostname())
}

func canonicalHTTPSURL(u *url.URL) string {
	clone := *u
	clone.Scheme = "https"
	clone.Host = strings.ToLower(u.Hostname())
	return clone.String()
}

func hasExplicitScheme(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{"http:", "https:", "file:", "javascript:", "data:"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func (lc *LineClient) resolveAvatar(chatMid string, isGroup bool, picturePath string) (avatarTarget, bool) {
	trimmed := strings.TrimSpace(picturePath)
	if trimmed == "" {
		return avatarTarget{}, true
	}
	if hasControlChar(trimmed) || strings.ContainsAny(trimmed, "\\ ") {
		return avatarTarget{err: errUnsupportedAvatarURL}, false
	}
	if hasExplicitScheme(trimmed) {
		if line.IsOBSAvatarURL(trimmed) {
			parsed, err := url.Parse(trimmed)
			if err != nil || hasDotDotSegment(parsed.Path) {
				return avatarTarget{err: errUnsupportedAvatarURL}, false
			}
			canonical := canonicalHTTPSURL(parsed)
			return avatarTarget{
				kind:     avatarTargetOBSURL,
				url:      canonical,
				cacheKey: lc.obsURLAvatarCacheKey(canonical),
			}, false
		}
		parsed, err := url.Parse(trimmed)
		if err != nil || !isAllowedPublicAvatarURL(parsed) {
			return avatarTarget{err: errUnsupportedAvatarURL}, false
		}
		canonical := canonicalHTTPSURL(parsed)
		return avatarTarget{
			kind:     avatarTargetCDN,
			url:      canonical,
			cacheKey: canonical,
		}, false
	}

	rel := strings.TrimLeft(trimmed, "/")
	if rel == "" || hasDotDotSegment(rel) {
		return avatarTarget{err: errUnsupportedAvatarURL}, false
	}
	if isGroup && chatMid != "" && !strings.HasPrefix(trimmed, "/0") && !strings.HasPrefix(trimmed, "0") {
		return avatarTarget{
			kind:     avatarTargetGroupOBS,
			chatMid:  chatMid,
			cacheKey: lc.obsGroupAvatarCacheKey(chatMid, trimmed),
		}, false
	}

	if !isGroup && strings.HasPrefix(rel, "os/p/") {
		rel = "r/talk/p/" + strings.TrimPrefix(rel, "os/p/")
	}
	parsed, err := url.Parse(lineProfileCDNBaseURL + "/" + rel)
	if err != nil || parsed.Scheme != "https" || parsed.Host != lineProfileCDNHost || parsed.User != nil || parsed.Path == "" || parsed.Path == "/" || hasDotDotSegment(parsed.Path) {
		return avatarTarget{err: errUnsupportedAvatarURL}, false
	}
	normalized := parsed.String()
	return avatarTarget{
		kind:     avatarTargetCDN,
		url:      normalized,
		cacheKey: normalized,
	}, false
}

func (lc *LineClient) isMissingAvatar(key string) bool {
	return lc.connector().isMissingAvatar(key)
}

func (lc *LineClient) markMissingAvatar(ctx context.Context, key string) {
	lc.connector().markMissingAvatar(ctx, key)
}

func (lc *LineClient) clearMissingAvatar(ctx context.Context, key string) {
	lc.connector().clearMissingAvatar(ctx, key)
}

func (lc *LineClient) clearMissingAvatarForChat(ctx context.Context, chatMid, picturePath string) {
	conn := lc.connector()
	if conn == nil {
		return
	}
	if chatMid != "" {
		conn.clearMissingAvatarPrefix(ctx, lc.obsGroupAvatarPrefix(chatMid))
	}
	target, remove := lc.resolveAvatar(chatMid, true, picturePath)
	if !remove && target.err == nil && target.cacheKey != "" {
		conn.clearMissingAvatar(ctx, target.cacheKey)
	}
}

func (lc *LineClient) avatarFromTarget(picturePath string, target avatarTarget, remove bool) *bridgev2.Avatar {
	if remove {
		return &bridgev2.Avatar{Remove: true}
	}
	if target.err != nil {
		if lc != nil && lc.UserLogin != nil && lc.UserLogin.Bridge != nil {
			lc.UserLogin.Bridge.Log.Debug().
				Err(target.err).
				Str("picture_path_shape", shape.URL(picturePath)).
				Msg("Ignoring unsupported LINE avatar URL")
		}
		return nil
	}
	if lc.isMissingAvatar(target.cacheKey) {
		return nil
	}
	return &bridgev2.Avatar{
		ID: networkid.AvatarID(picturePath),
		Get: func(ctx context.Context) ([]byte, error) {
			return lc.fetchAvatarTarget(ctx, target)
		},
	}
}

func (lc *LineClient) avatarFromPicturePath(picturePath string) *bridgev2.Avatar {
	target, remove := lc.resolveAvatar("", false, picturePath)
	return lc.avatarFromTarget(picturePath, target, remove)
}

func (lc *LineClient) avatarForChat(chat *line.Chat) *bridgev2.Avatar {
	if chat == nil {
		return &bridgev2.Avatar{Remove: true}
	}
	isGroup := chat.Extra.GroupExtra != nil || isChatMID(chat.ChatMid)
	target, remove := lc.resolveAvatar(chat.ChatMid, isGroup, chat.PicturePath)
	return lc.avatarFromTarget(chat.PicturePath, target, remove)
}

func (lc *LineClient) acquireAvatarSlots(ctx context.Context) (func(), error) {
	lc.avatarSlotsOnce.Do(func() {
		lc.avatarSlots = make(chan struct{}, avatarDownloadConcurrency)
	})
	select {
	case lc.avatarSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	var podSem chan struct{}
	if conn := lc.connector(); conn != nil {
		podSem = conn.avatarDownloadSem()
	}
	if podSem != nil {
		select {
		case podSem <- struct{}{}:
		case <-ctx.Done():
			<-lc.avatarSlots
			return nil, ctx.Err()
		}
	}

	return func() {
		if podSem != nil {
			<-podSem
		}
		<-lc.avatarSlots
	}, nil
}

func (lc *LineClient) fetchAvatarTarget(ctx context.Context, target avatarTarget) ([]byte, error) {
	if target.err != nil {
		return nil, target.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if lc.isMissingAvatar(target.cacheKey) {
		return nil, errAvatarNotFound
	}

	var data []byte
	var err error
	if target.kind == avatarTargetCDN {
		data, err = lc.downloadPublicAvatar(ctx, target)
	} else {
		data, err = lc.downloadOBSAvatar(ctx, target)
	}
	if err == nil {
		lc.clearMissingAvatar(ctx, target.cacheKey)
		return data, nil
	}
	if errors.Is(err, errAvatarNotFound) && ctx.Err() == nil {
		lc.markMissingAvatar(ctx, target.cacheKey)
		evt := zerolog.Ctx(ctx).Debug().Str("avatar_kind", string(target.kind))
		if target.url != "" {
			evt = evt.Str("avatar_url_shape", shape.URL(target.url))
		}
		evt.Msg("Cached missing LINE avatar")
	}
	return nil, err
}

func (lc *LineClient) downloadPublicAvatar(ctx context.Context, target avatarTarget) ([]byte, error) {
	release, err := lc.acquireAvatarSlots(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	base := lc.HTTPClient
	if base == nil {
		base = newCDNHTTPClient()
		defer base.CloseIdleConnections()
	}
	httpClient := *base
	httpClient.Timeout = line.AvatarHTTPTimeout
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || !isAllowedPublicAvatarURL(req.URL) {
			return errUnsupportedAvatarURL
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.url, nil)
	if err != nil {
		return nil, line.UnwrapURLError(err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, line.UnwrapURLError(err)
	}
	if resp.StatusCode == http.StatusOK {
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, line.MaxAvatarDownloadBytes+1))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if int64(len(data)) > line.MaxAvatarDownloadBytes {
			return nil, line.ErrOBSObjectTooLarge
		}
		return data, nil
	}
	obsMiss := resp.Header.Get("X-Obs-Debug-Id") != ""
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil, fmt.Errorf("%w: status=%d kind=%s obs_miss=%t", errAvatarNotFound, resp.StatusCode, target.kind, obsMiss)
	}
	return nil, fmt.Errorf("unexpected avatar response status=%d kind=%s obs_miss=%t url_shape=%s", resp.StatusCode, target.kind, obsMiss, shape.URL(target.url))
}

func (lc *LineClient) downloadOBSAvatar(ctx context.Context, target avatarTarget) ([]byte, error) {
	obsURL := target.url
	if target.kind == avatarTargetGroupOBS {
		var err error
		obsURL, err = line.ChatPictureOBSURL(target.chatMid)
		if err != nil {
			return nil, err
		}
	}

	for attempt := 0; ; attempt++ {
		fromCache := lc.obsTokenCache.HasToken()
		client, obsToken, err := callLineResult(lc, ctx, func(client *line.Client) (string, error) {
			return client.AcquireEncryptedAccessTokenContext(ctx)
		})
		if err != nil {
			return nil, err
		}
		if lc.HTTPClient != nil && lc.HTTPClient.Transport != nil && client.OBSClient != nil && client.OBSClient.Transport == nil {
			client.OBSClient = &http.Client{Transport: lc.HTTPClient.Transport}
		}

		release, err := lc.acquireAvatarSlots(ctx)
		if err != nil {
			return nil, err
		}
		data, err := client.DownloadOBSPictureURLWithToken(ctx, obsURL, obsToken)
		release()
		if err == nil {
			return data, nil
		}
		if line.HTTPStatusCode(err) == http.StatusUnauthorized && attempt == 0 && fromCache {
			lc.obsTokenCache.Invalidate()
			continue
		}
		if errors.Is(err, line.ErrOBSObjectNotFound) {
			status := line.HTTPStatusCode(err)
			if status == 0 {
				status = http.StatusNotFound
			}
			return nil, fmt.Errorf("%w: status=%d kind=%s: %w", errAvatarNotFound, status, target.kind, err)
		}
		return nil, err
	}
}
