package connector

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

const noE2EETTL = 1 * time.Hour

var keyFetchRetryDelays = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}

const keyFetchRetryCooldown = 1 * time.Minute

var (
	negotiateE2EEPublicKeyWithClient = func(ctx context.Context, client *line.Client, mid string) (*line.E2EEPublicKey, error) {
		return client.NegotiateE2EEPublicKeyContext(ctx, mid)
	}
	getE2EEPublicKeyWithClient = func(ctx context.Context, client *line.Client, mid string, keyVersion, keyID int) (*line.E2EEPublicKey, error) {
		return client.GetE2EEPublicKeyContext(ctx, mid, keyVersion, keyID)
	}
)

func callLineKeyFetch[T any](lc *LineClient, ctx context.Context, client *line.Client, call func(*line.Client) (T, error)) (*line.Client, T, error) {
	for attempt := 0; ; attempt++ {
		var res T
		var err error
		client, res, err = callLineResultUsing(lc, ctx, client, call)
		if err == nil {
			lc.keyFetchRetryCooldownUntil.Store(0)
			return client, res, nil
		}
		if !isTransientLineError(err) || lc.inKeyFetchRetryCooldown() {
			return client, res, err
		}
		if attempt >= len(keyFetchRetryDelays) {
			lc.keyFetchRetryCooldownUntil.Store(time.Now().Add(keyFetchRetryCooldown).UnixNano())
			return client, res, err
		}
		lc.UserLogin.Bridge.Log.Debug().Err(err).Int("attempt", attempt+1).Msg("Retrying LINE key fetch after transient error")
		if !lc.waitForKeyFetchRetry(ctx, keyFetchRetryDelays[attempt]) {
			return client, res, err
		}
	}
}

func (lc *LineClient) inKeyFetchRetryCooldown() bool {
	return time.Now().UnixNano() < lc.keyFetchRetryCooldownUntil.Load()
}

func (lc *LineClient) waitForKeyFetchRetry(ctx context.Context, delay time.Duration) bool {
	var runDone <-chan struct{}
	lc.runMu.Lock()
	if lc.activeRun != nil {
		runDone = lc.activeRun.ctx.Done()
	}
	lc.runMu.Unlock()
	stopDone := lc.stopContext().Done()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-runDone:
		return false
	case <-stopDone:
		return false
	case <-timer.C:
		return true
	}
}

func groupKeyFetchError(groupKeyID int, err error) error {
	if groupKeyID == 0 && line.IsNotAMemberError(err) {
		return fmt.Errorf("%w: latest group key lookup reported not a member: %w", line.ErrNoUsableE2EEGroupKey, err)
	}
	if line.IsGroupKeyNotFound(err) {
		return fmt.Errorf("%w: %w", line.ErrGroupKeyNotFound, err)
	}
	if line.IsNoUsableE2EEGroupKey(err) {
		return fmt.Errorf("%w: %w", line.ErrNoUsableE2EEGroupKey, err)
	}
	return err
}

func (lc *LineClient) ensureGroupKey(ctx context.Context, chatMid string, groupKeyID int) error {
	mgr := lc.e2eeManager()
	if mgr == nil {
		return errLineE2EENotInitialized
	}
	if mgr.HasGroupKey(chatMid, groupKeyID) {
		return nil
	}
	generation, err := mgr.GroupKeyError(chatMid, groupKeyID)
	if err != nil {
		return err
	}
	err = lc.fetchAndUnwrapGroupKey(ctx, chatMid, groupKeyID)
	if errors.Is(err, e2ee.ErrMissingOwnPrivateKey) || errors.Is(err, line.ErrGroupKeyNotFound) ||
		errors.Is(err, line.ErrNoUsableE2EEGroupKey) {
		mgr.SetGroupKeyError(chatMid, groupKeyID, err, generation)
	}
	return err
}

// fetchAndUnwrapGroupKey retrieves a specific group key (or the latest when groupKeyID == 0)
// and unwraps it so the E2EE manager can encrypt/decrypt group messages.
// If the chat has no latest group key yet (TalkException code 5), it registers one and retries.
func (lc *LineClient) fetchAndUnwrapGroupKey(ctx context.Context, chatMid string, groupKeyID int) error {
	mgr := lc.e2eeManager()
	if mgr == nil {
		return errLineE2EENotInitialized
	}

	client := lc.newClient()
	fetch := func(client *line.Client) (*line.E2EEGroupSharedKey, error) {
		var sharedKey *line.E2EEGroupSharedKey
		var err error
		if groupKeyID > 0 {
			sharedKey, err = client.GetE2EEGroupSharedKeyContext(ctx, chatMid, groupKeyID)
		} else {
			sharedKey, err = client.GetLastE2EEGroupSharedKeyContext(ctx, chatMid)
		}
		return sharedKey, groupKeyFetchError(groupKeyID, err)
	}

	client, sharedKey, err := callLineKeyFetch(lc, ctx, client, fetch)
	if err != nil && groupKeyID == 0 && line.IsGroupKeyNotFound(err) {
		lc.UserLogin.Bridge.Log.Info().Str("chat_mid", chatMid).
			Msg("No group key found, auto-registering")
		if registerErr := lc.autoRegisterGroupKey(ctx, chatMid); registerErr != nil {
			lc.UserLogin.Bridge.Log.Warn().Err(registerErr).Str("chat_mid", chatMid).
				Msg("Auto-register group key failed")
			return fmt.Errorf("auto-register group key: %w", registerErr)
		}
		client, sharedKey, err = callLineResultUsing(lc, ctx, client, fetch)
	}
	if err != nil {
		return err
	}
	if sharedKey == nil {
		return fmt.Errorf("no group shared key returned for %s", chatMid)
	}

	unwrap := func(sharedKey *line.E2EEGroupSharedKey) error {
		lc.UserLogin.Bridge.Log.Debug().
			Str("chat_mid", chatMid).
			Int("group_key_id", sharedKey.GroupKeyID).
			Int("creator_key_id", sharedKey.CreatorKeyID).
			Int("receiver_key_id", sharedKey.ReceiverKeyID).
			Int("spec_version", sharedKey.SpecVersion).
			Msg("Fetched group shared key")

		if _, _, err := lc.ensurePeerKey(ctx, sharedKey.Creator); err != nil {
			return fmt.Errorf("failed to ensure creator key: %w", err)
		}
		if _, _, err := lc.ensurePeerKeyByID(ctx, sharedKey.Creator, sharedKey.CreatorKeyID); err != nil {
			return fmt.Errorf("failed to ensure creator key id %d: %w", sharedKey.CreatorKeyID, err)
		}

		unwrappedID, err := mgr.UnwrapGroupSharedKey(chatMid, sharedKey)
		if err != nil {
			return fmt.Errorf("failed to unwrap group key: %w", err)
		}

		lc.UserLogin.Bridge.Log.Debug().
			Str("chat_mid", chatMid).
			Int("group_key_id", sharedKey.GroupKeyID).
			Int("receiver_key_id", sharedKey.ReceiverKeyID).
			Int("unwrapped_id", unwrappedID).
			Msg("Unwrapped group shared key")

		return nil
	}

	err = unwrap(sharedKey)
	var missingKey *e2ee.MissingOwnKeyError
	if groupKeyID == 0 && errors.As(err, &missingKey) && lc.isRetiredOwnKey(missingKey.KeyID) {
		lc.UserLogin.Bridge.Log.Warn().Err(err).Str("chat_mid", chatMid).
			Msg("Latest group key targets a missing private key, registering a fresh group key")
		if registerErr := lc.autoRegisterGroupKey(ctx, chatMid); registerErr != nil {
			return fmt.Errorf("%w (fresh group key registration failed: %v)", err, registerErr)
		}
		_, sharedKey, err = callLineResultUsing(lc, ctx, client, fetch)
		if err != nil {
			return fmt.Errorf("failed to fetch fresh group key after registration: %w", err)
		}
		if sharedKey == nil {
			return fmt.Errorf("no fresh group shared key returned for %s", chatMid)
		}
		err = unwrap(sharedKey)
	}

	return err
}

func (lc *LineClient) isRetiredOwnKey(keyID int) bool {
	mgr := lc.e2eeManager()
	if mgr == nil {
		return false
	}
	myRawKeyID, _, err := mgr.MyKeyIDs()
	return err == nil && keyID < myRawKeyID
}

func (lc *LineClient) ensurePeerKey(ctx context.Context, mid string) (int, string, error) {
	lc.cacheMu.Lock()
	if lc.peerKeys == nil {
		lc.peerKeys = make(map[string]peerKeyInfo)
	}
	cached, ok := lc.peerKeys[mid]
	lc.cacheMu.Unlock()
	if ok {
		// Cached as Letter Sealing off — return error unless TTL expired
		if cached.noE2EE {
			if time.Since(cached.checkedAt) < noE2EETTL {
				return 0, "", line.ErrNoUsableE2EEPublicKey
			}
			// TTL expired, re-negotiate below
		} else if cached.raw != 0 && cached.pub != "" {
			if mgr := lc.e2eeManager(); mgr != nil {
				mgr.RegisterPeerPublicKey(mid, cached.raw, cached.pub)
			}
			return cached.raw, cached.pub, nil
		}
	}
	_, res, err := callLineKeyFetch(lc, ctx, nil, func(client *line.Client) (*line.E2EEPublicKey, error) {
		return negotiateE2EEPublicKeyWithClient(ctx, client, mid)
	})
	if err != nil {
		// Cache negative result so we don't keep hitting the API
		if line.IsNoUsableE2EEPublicKey(err) {
			lc.markPeerNoE2EE(mid)
			lc.UserLogin.Bridge.Log.Info().Str("peer", mid).Msg("Peer has Letter Sealing disabled, will send plain text")
		}
		return 0, "", err
	}
	keyID, err := res.KeyID.Int64()
	if err != nil {
		return 0, "", err
	}
	pk := peerKeyInfo{raw: int(keyID), pub: res.PublicKey}
	lc.cacheMu.Lock()
	lc.peerKeys[mid] = pk
	lc.cacheMu.Unlock()
	if mgr := lc.e2eeManager(); mgr != nil {
		mgr.RegisterPeerPublicKey(mid, pk.raw, pk.pub)
	}
	return pk.raw, pk.pub, nil
}

func (lc *LineClient) markPeerNoE2EE(mid string) {
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	if lc.peerKeys == nil {
		lc.peerKeys = make(map[string]peerKeyInfo)
	}
	lc.peerKeys[mid] = peerKeyInfo{noE2EE: true, checkedAt: time.Now()}
}

// isGroupNoE2EE checks if a group is cached as having no E2EE shared key.
func (lc *LineClient) isGroupNoE2EE(chatMid string) bool {
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	if lc.noE2EEGroups == nil {
		return false
	}
	checkedAt, ok := lc.noE2EEGroups[chatMid]
	return ok && time.Since(checkedAt) < noE2EETTL
}

// markGroupNoE2EE caches a group as having no E2EE shared key.
func (lc *LineClient) markGroupNoE2EE(chatMid string) {
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	if lc.noE2EEGroups == nil {
		lc.noE2EEGroups = make(map[string]time.Time)
	}
	lc.noE2EEGroups[chatMid] = time.Now()
}

// clearGroupNoE2EE removes a group from the noE2EE cache (e.g., when we receive encrypted messages).
func (lc *LineClient) clearGroupNoE2EE(chatMid string) {
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	delete(lc.noE2EEGroups, chatMid)
}

func (lc *LineClient) cacheGroupMemberMIDs(chatMid string, mids []string) {
	// A self-only result is ambiguous: LINE sometimes returns an empty member
	// map for active groups. Keep a previously complete list for fallback.
	if len(mids) <= 1 {
		return
	}
	lc.cacheMu.Lock()
	defer lc.cacheMu.Unlock()
	if lc.groupMemberCache == nil {
		lc.groupMemberCache = make(map[string][]string)
	}
	lc.groupMemberCache[chatMid] = append([]string(nil), mids...)
}

// autoRegisterGroupKey uses LINE's current member/key snapshot for registration.
func (lc *LineClient) autoRegisterGroupKey(ctx context.Context, chatMid string) error {
	return lc.registerGroupKey(ctx, chatMid)
}
func (lc *LineClient) ensurePeerKeyByID(ctx context.Context, mid string, keyID int) (int, string, error) {
	lc.cacheMu.Lock()
	if lc.peerKeys == nil {
		lc.peerKeys = make(map[string]peerKeyInfo)
	}
	cached, ok := lc.peerKeys[mid]
	lc.cacheMu.Unlock()
	if ok && cached.raw == keyID && cached.pub != "" {
		if mgr := lc.e2eeManager(); mgr != nil {
			mgr.RegisterPeerPublicKey(mid, cached.raw, cached.pub)
		}
		return cached.raw, cached.pub, nil
	}

	// keyVersion 1
	_, res, err := callLineKeyFetch(lc, ctx, nil, func(client *line.Client) (*line.E2EEPublicKey, error) {
		return getE2EEPublicKeyWithClient(ctx, client, mid, 1, keyID)
	})
	if err != nil {
		return 0, "", err
	}

	resKeyID, err := res.KeyID.Int64()
	if err != nil {
		return 0, "", err
	}

	if int(resKeyID) != keyID {
		return 0, "", fmt.Errorf("fetched key ID %d does not match requested %d", resKeyID, keyID)
	}

	pk := peerKeyInfo{raw: int(resKeyID), pub: res.PublicKey}
	// Cache the fetched key so subsequent lookups reuse it.
	lc.cacheMu.Lock()
	lc.peerKeys[mid] = pk
	lc.cacheMu.Unlock()
	if mgr := lc.e2eeManager(); mgr != nil {
		mgr.RegisterPeerPublicKey(mid, pk.raw, pk.pub)
	}
	return pk.raw, pk.pub, nil
}

func (lc *LineClient) ensurePeerKeyForMessage(ctx context.Context, msg *line.Message) error {
	if abortErr := lc.decryptAbortError(ctx, nil); abortErr != nil {
		return abortErr
	}
	mgr := lc.e2eeManager()
	if mgr == nil || len(msg.Chunks) < 5 {
		return nil
	}

	// If we receive an encrypted message from a peer we cached as noE2EE,
	// they must have enabled Letter Sealing — invalidate the cache.
	lc.cacheMu.Lock()
	if lc.peerKeys != nil {
		if cached, ok := lc.peerKeys[msg.From]; ok && cached.noE2EE {
			delete(lc.peerKeys, msg.From)
			lc.cacheMu.Unlock()
			lc.UserLogin.Bridge.Log.Info().Str("peer", msg.From).Msg("Received encrypted message from peer previously cached as noE2EE, invalidating cache")
		} else {
			lc.cacheMu.Unlock()
		}
	} else {
		lc.cacheMu.Unlock()
	}

	senderKeyID, err1 := e2ee.DecodeKeyID(msg.Chunks[len(msg.Chunks)-2])
	if err1 != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err1).Msg("Failed to decode sender key ID")
		return nil
	}
	myRaw, _, errMy := mgr.MyKeyIDs()
	if errMy != nil {
		if abortErr := lc.decryptAbortError(ctx, errMy); abortErr != nil {
			return abortErr
		}
		lc.UserLogin.Bridge.Log.Warn().Err(errMy).Msg("Failed to get own key IDs")
		return nil
	}

	// For group messages, chunks are [first, body, tag, senderKeyID, groupKeyID].
	// We only need the sender's public key to create the decryption channel.
	if ToType(msg.ToType) == ToRoom || ToType(msg.ToType) == ToGroup {
		if (msg.From == "" || lc.isOwnMid(msg.From)) && mgr.IsMyKey(senderKeyID) {
			return nil
		}
		if mgr.HasMemberPublicKey(msg.From, senderKeyID) {
			return nil
		}
		lc.UserLogin.Bridge.Log.Debug().Int("peer_key_id", senderKeyID).Str("peer_mid", msg.From).Msg("Fetching peer public key for group decrypt")
		if _, _, err := lc.ensurePeerKeyByID(ctx, msg.From, senderKeyID); err != nil {
			if abortErr := lc.decryptAbortError(ctx, err); abortErr != nil {
				return abortErr
			}
			lc.UserLogin.Bridge.Log.Warn().Err(err).Str("peer", msg.From).Int("key_id", senderKeyID).Msg("Failed to fetch sender peer key for group decrypt")
		}
		return nil
	}

	// 1:1 message handling
	receiverKeyID, err2 := e2ee.DecodeKeyID(msg.Chunks[len(msg.Chunks)-1])
	if err2 != nil {
		lc.UserLogin.Bridge.Log.Warn().Err(err2).Msg("Failed to decode receiver key ID")
		return nil
	}
	peerRaw := senderKeyID
	peerMid := msg.From
	// Treat the message as self-sent if the sender key is any of OUR devices'
	// keys (the user's keychain shares private keys across devices). myRaw
	// only points to the latest one, so we must check the full set.
	if mgr.IsMyKey(senderKeyID) {
		peerRaw = receiverKeyID
		peerMid = msg.To
	}
	if peerRaw == 0 || peerRaw == myRaw {
		return nil
	}
	if mgr.HasPeerPublicKey(peerRaw) {
		return nil
	}
	lc.UserLogin.Bridge.Log.Debug().Int("peer_key_id", peerRaw).Str("peer_mid", peerMid).Msg("Fetching peer public key for decrypt")
	if _, _, err := lc.ensurePeerKeyByID(ctx, peerMid, peerRaw); err != nil {
		if abortErr := lc.decryptAbortError(ctx, err); abortErr != nil {
			return abortErr
		}
		lc.UserLogin.Bridge.Log.Debug().Err(err).Int("key_id", peerRaw).Msg("ensurePeerKeyByID failed, trying NegotiateE2EEPublicKey")
		if _, _, err2 := lc.ensurePeerKey(ctx, peerMid); err2 != nil {
			if abortErr := lc.decryptAbortError(ctx, err2); abortErr != nil {
				return abortErr
			}
			lc.UserLogin.Bridge.Log.Warn().Err(err2).Str("peer", peerMid).Int("key_id", peerRaw).Msg("Failed to fetch peer key for decrypt")
		}
	}
	return nil
}
