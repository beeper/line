package line

import (
	"bytes"
	"crypto/aes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/beeper/line/pkg/ltsm"
	"github.com/beeper/line/pkg/thrift"
)

const exportedKeyMagic = "LKEY"

const exportedKeySize = 4 + 4 + 4 + 32 + 32

type keyEntry struct {
	version  int
	rawKeyID int
	privKey  []byte
	pubKey   []byte
}

type channelKey struct {
	keyID         int
	peerPublicKey string
}

type SecretResult struct {
	Secret       string `json:"secret"`
	Pin          string `json:"pin"`
	PublicKeyHex string `json:"publicKeyHex"`
}

type UnwrappedKey struct {
	KeyID    int    `json:"keyId"`
	Exported string `json:"exported"`
	Version  int    `json:"version"`
	RawKeyID int    `json:"rawKeyId"`
}

type Runner struct {
	mu               sync.Mutex
	failure          error
	loginPrivKey     []byte
	keys             map[int]*keyEntry
	registrationKeys map[int]struct{}
	channels         map[int]*ltsm.Channel
	channelsByKey    map[channelKey]int
	nextID           int
}

var (
	globalRunner *Runner
	runnerOnce   sync.Once
	runnerErr    error
)

var ErrRunnerClosed = errors.New("crypto runner closed")

func GetRunner() (*Runner, error) {
	runnerOnce.Do(func() { globalRunner, runnerErr = NewRunner() })
	return globalRunner, runnerErr
}

func NewRunner() (*Runner, error) {
	return &Runner{
		keys:     make(map[int]*keyEntry),
		channels: make(map[int]*ltsm.Channel),
		nextID:   1,
	}, nil
}

func (r *Runner) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure == nil {
		r.failure = ErrRunnerClosed
		r.loginPrivKey = nil
		r.keys = nil
		r.registrationKeys = nil
		r.channels = nil
		r.channelsByKey = nil
	}
}

func (r *Runner) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failure
}

func (r *Runner) putKey(entry *keyEntry) int {
	id := r.nextID
	r.nextID++
	r.keys[id] = entry
	return id
}

func (r *Runner) getKey(id int) (*keyEntry, error) {
	k, ok := r.keys[id]
	if !ok {
		return nil, fmt.Errorf("invalid key id: %d", id)
	}
	return k, nil
}

func (r *Runner) putChannel(ch *ltsm.Channel) int {
	id := r.nextID
	r.nextID++
	r.channels[id] = ch
	return id
}

func (r *Runner) getChannel(id int) (*ltsm.Channel, error) {
	ch, ok := r.channels[id]
	if !ok {
		return nil, fmt.Errorf("invalid channel id: %d", id)
	}
	return ch, nil
}

func (r *Runner) KeyGenerate() (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return 0, r.failure
	}
	priv, pub, err := ltsm.GenerateKeyPair()
	if err != nil {
		return 0, err
	}
	return r.putKey(&keyEntry{version: 1, privKey: priv, pubKey: pub}), nil
}

func (r *Runner) RegistrationKeyGenerate() (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return 0, r.failure
	}
	priv, pub, err := ltsm.GenerateKeyPair()
	if err != nil {
		return 0, err
	}
	id := r.putKey(&keyEntry{version: 1, privKey: priv, pubKey: pub})
	if r.registrationKeys == nil {
		r.registrationKeys = make(map[int]struct{})
	}
	r.registrationKeys[id] = struct{}{}
	return id, nil
}

func (r *Runner) RegistrationKeyRelease(keyID int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return r.failure
	}
	delete(r.registrationKeys, keyID)
	delete(r.keys, keyID)
	return nil
}

func (r *Runner) StorageInit(_, _, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failure
}

func (r *Runner) StorageDecrypt(ciphertext string) (string, error) {
	return "", errors.New("LTSM white-box storage is not supported on LEGY protocol")
}

func (r *Runner) StorageEncrypt(plaintext string) (string, error) {
	return "", errors.New("LTSM white-box storage is not supported on LEGY protocol")
}

func encodeExportedKey(version, rawKeyID int, priv, pub []byte) string {
	var buf [exportedKeySize]byte
	copy(buf[0:4], exportedKeyMagic)
	binary.BigEndian.PutUint32(buf[4:8], uint32(version))
	binary.BigEndian.PutUint32(buf[8:12], uint32(rawKeyID))
	copy(buf[12:44], priv)
	copy(buf[44:76], pub)
	return base64.StdEncoding.EncodeToString(buf[:])
}

func decodeExportedKey(b64 string) (*keyEntry, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("invalid key: %w", err)
	}
	if len(raw) != exportedKeySize || string(raw[:4]) != exportedKeyMagic {
		return nil, errors.New("unsupported legacy LTSM key format; re-login required")
	}
	version := int(binary.BigEndian.Uint32(raw[4:8]))
	rawKeyID := int(binary.BigEndian.Uint32(raw[8:12]))
	priv := append([]byte(nil), raw[12:44]...)
	pub := append([]byte(nil), raw[44:76]...)
	derivedPub, err := ltsm.PublicKeyFromPrivate(priv)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(derivedPub, pub) {
		return nil, errors.New("exported E2EE key pair mismatch")
	}
	return &keyEntry{
		version:  version,
		rawKeyID: rawKeyID,
		privKey:  priv,
		pubKey:   pub,
	}, nil
}

func (r *Runner) LoginUnwrapKeyChain(serverPubB64, encryptedKeyChainB64 string) ([]UnwrappedKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return nil, r.failure
	}
	if len(r.loginPrivKey) != 32 {
		return nil, errors.New("login key not initialized")
	}
	normalizedServerPub, err := normalizeServerPublicKeyB64(serverPubB64)
	if err != nil {
		return nil, err
	}
	serverPubBytes, err := base64.StdEncoding.DecodeString(normalizedServerPub)
	if err != nil {
		return nil, fmt.Errorf("invalid server public key: %w", err)
	}
	encKeyChainBytes, err := base64.StdEncoding.DecodeString(encryptedKeyChainB64)
	if err != nil {
		return nil, fmt.Errorf("invalid encrypted key chain: %w", err)
	}
	ch, err := ltsm.NewChannel(r.loginPrivKey, serverPubBytes)
	if err != nil {
		return nil, err
	}
	plainKeyChain, err := ch.DecryptKeyChain(encKeyChainBytes)
	if err != nil {
		return nil, fmt.Errorf("decrypt key chain: %w", err)
	}
	root, err := thrift.ReadCompactStruct(plainKeyChain)
	if err != nil {
		return nil, fmt.Errorf("decode key chain thrift: %w", err)
	}
	rawEntries := root.List(1)
	if len(rawEntries) == 0 {
		return nil, errors.New("login keychain is empty")
	}
	seen := make(map[int]struct{}, len(rawEntries))
	keys := make([]UnwrappedKey, 0, len(rawEntries))
	for i, item := range rawEntries {
		entry := thrift.AsStruct(item)
		if entry == nil {
			return nil, fmt.Errorf("keychain entry %d is not a struct", i)
		}
		version := int(entry.I32(1))
		rawKeyID := int(entry.I32(2))
		pubKey := entry.Bytes(4)
		privKey := entry.Bytes(5)
		if rawKeyID <= 0 {
			return nil, fmt.Errorf("keychain entry %d has invalid keyId %d", i, rawKeyID)
		}
		if _, dup := seen[rawKeyID]; dup {
			return nil, fmt.Errorf("keychain contains duplicate keyId %d", rawKeyID)
		}
		seen[rawKeyID] = struct{}{}
		if len(privKey) != 32 || len(pubKey) != 32 {
			return nil, fmt.Errorf("keychain entry %d has invalid key lengths (priv=%d pub=%d)", i, len(privKey), len(pubKey))
		}
		derivedPub, err := ltsm.PublicKeyFromPrivate(privKey)
		if err != nil {
			return nil, fmt.Errorf("keychain entry %d derive pubkey: %w", i, err)
		}
		if !bytes.Equal(derivedPub, pubKey) {
			return nil, fmt.Errorf("keychain entry %d key pair mismatch", i)
		}
		id := r.putKey(&keyEntry{
			version:  version,
			rawKeyID: rawKeyID,
			privKey:  privKey,
			pubKey:   pubKey,
		})
		keys = append(keys, UnwrappedKey{
			KeyID:    id,
			Exported: encodeExportedKey(version, rawKeyID, privKey, pubKey),
			Version:  version,
			RawKeyID: rawKeyID,
		})
	}
	return keys, nil
}

func (r *Runner) KeyLoad(b64Key string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return 0, r.failure
	}
	entry, err := decodeExportedKey(b64Key)
	if err != nil {
		return 0, err
	}
	return r.putKey(entry), nil
}

func (r *Runner) KeyGetID(keyID int) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return 0, r.failure
	}
	entry, err := r.getKey(keyID)
	if err != nil {
		return 0, err
	}
	return entry.rawKeyID, nil
}

func (r *Runner) KeyGetPublic(keyID int) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return "", r.failure
	}
	entry, err := r.getKey(keyID)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(entry.pubKey), nil
}

func (r *Runner) KeyDestroy(keyID int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return r.failure
	}
	for ck, chanID := range r.channelsByKey {
		if ck.keyID == keyID {
			delete(r.channels, chanID)
			delete(r.channelsByKey, ck)
		}
	}
	delete(r.registrationKeys, keyID)
	delete(r.keys, keyID)
	return nil
}

func (r *Runner) ChannelCreate(keyID int, peerPublicB64 string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return 0, r.failure
	}
	if _, ok := r.registrationKeys[keyID]; ok {
		return 0, errors.New("registration key cannot be used to create a channel")
	}
	entry, err := r.getKey(keyID)
	if err != nil {
		return 0, err
	}
	normalizedPeer, err := NormalizePeerPublicKeyB64(peerPublicB64)
	if err != nil {
		return 0, err
	}
	ck := channelKey{keyID: keyID, peerPublicKey: normalizedPeer}
	if existing, ok := r.channelsByKey[ck]; ok {
		return existing, nil
	}
	peerPubBytes, err := base64.StdEncoding.DecodeString(normalizedPeer)
	if err != nil {
		return 0, fmt.Errorf("invalid peer public key: %w", err)
	}
	ch, err := ltsm.NewChannel(entry.privKey, peerPubBytes)
	if err != nil {
		return 0, err
	}
	id := r.putChannel(ch)
	if r.channelsByKey == nil {
		r.channelsByKey = make(map[channelKey]int)
	}
	r.channelsByKey[ck] = id
	return id, nil
}

func (r *Runner) ChannelUnwrapGroupSharedKey(channelID int, encryptedSharedKeyB64 string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return 0, r.failure
	}
	ch, err := r.getChannel(channelID)
	if err != nil {
		return 0, err
	}
	encKey, err := base64.StdEncoding.DecodeString(encryptedSharedKeyB64)
	if err != nil {
		return 0, fmt.Errorf("invalid encrypted group shared key: %w", err)
	}
	groupPriv, err := ch.UnwrapGroupSharedKey(encKey)
	if err != nil {
		return 0, err
	}
	groupPub, err := ltsm.PublicKeyFromPrivate(groupPriv)
	if err != nil {
		return 0, err
	}
	return r.putKey(&keyEntry{
		version: 1,
		privKey: groupPriv,
		pubKey:  groupPub,
	}), nil
}

func (r *Runner) ChannelWrapGroupSharedKey(channelID int, keyID int) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return "", r.failure
	}
	ch, err := r.getChannel(channelID)
	if err != nil {
		return "", err
	}
	entry, err := r.getKey(keyID)
	if err != nil {
		return "", err
	}
	wrapped, err := ch.WrapGroupSharedKey(entry.privKey)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(wrapped), nil
}

func (r *Runner) WrapRegistrationGroupKey(channelIDs []int) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return nil, r.failure
	}
	groupPriv, _, err := ltsm.GenerateKeyPair()
	if err != nil {
		return nil, err
	}
	out := make([]string, len(channelIDs))
	for i, chanID := range channelIDs {
		ch, err := r.getChannel(chanID)
		if err != nil {
			return nil, err
		}
		wrapped, err := ch.WrapGroupSharedKey(groupPriv)
		if err != nil {
			return nil, err
		}
		out[i] = base64.StdEncoding.EncodeToString(wrapped)
	}
	return out, nil
}

func (r *Runner) ChannelEncryptV1(channelID int, plaintext string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return "", r.failure
	}
	ch, err := r.getChannel(channelID)
	if err != nil {
		return "", err
	}
	ct, err := ch.EncryptV1([]byte(plaintext))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ct), nil
}

func (r *Runner) ChannelEncryptV2(channelID int, to, from string, senderKeyID, receiverKeyID, contentType, seq int, plaintext string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return "", r.failure
	}
	ch, err := r.getChannel(channelID)
	if err != nil {
		return "", err
	}
	ct, err := ch.EncryptV2(to, from, senderKeyID, receiverKeyID, contentType, int64(seq), []byte(plaintext))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ct), nil
}

func (r *Runner) ChannelDecryptV1(channelID, senderKeyID, receiverKeyID int, ciphertext string) (string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return "", "", r.failure
	}
	ch, err := r.getChannel(channelID)
	if err != nil {
		return "", "", err
	}
	ctBytes, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		return "", "", fmt.Errorf("invalid ciphertext: %w", err)
	}
	pt, err := ch.DecryptV1(ctBytes)
	if err != nil {
		return "", "", err
	}
	return string(pt), base64.StdEncoding.EncodeToString(pt), nil
}

func (r *Runner) ChannelDecryptV2(channelID int, to, from string, senderKeyID, receiverKeyID, contentType int, ciphertext string) (string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return "", "", r.failure
	}
	ch, err := r.getChannel(channelID)
	if err != nil {
		return "", "", err
	}
	ctBytes, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		return "", "", fmt.Errorf("invalid ciphertext: %w", err)
	}
	pt, err := ch.DecryptV2(to, from, senderKeyID, receiverKeyID, contentType, ctBytes)
	if err != nil {
		return "", "", err
	}
	return string(pt), base64.StdEncoding.EncodeToString(pt), nil
}

func (r *Runner) GenerateE2EESecret() (*SecretResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return nil, r.failure
	}
	priv, pub, err := ltsm.GenerateKeyPair()
	if err != nil {
		return nil, err
	}
	r.loginPrivKey = priv
	pin, err := generateLoginPIN()
	if err != nil {
		return nil, err
	}
	secret, err := buildLoginSecret(pin, pub)
	if err != nil {
		return nil, err
	}
	return &SecretResult{
		Secret:       secret,
		Pin:          pin,
		PublicKeyHex: hex.EncodeToString(pub),
	}, nil
}

func (r *Runner) GenerateConfirmHash(serverPublicKeyB64, encryptedKeyChainB64 string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return "", r.failure
	}
	if len(r.loginPrivKey) != 32 {
		return "", errors.New("login key not initialized")
	}
	normalizedServerPub, err := normalizeServerPublicKeyB64(serverPublicKeyB64)
	if err != nil {
		return "", err
	}
	serverPubBytes, err := base64.StdEncoding.DecodeString(normalizedServerPub)
	if err != nil {
		return "", fmt.Errorf("invalid server public key: %w", err)
	}
	encKeyChainBytes, err := base64.StdEncoding.DecodeString(encryptedKeyChainB64)
	if err != nil {
		return "", fmt.Errorf("invalid encrypted key chain: %w", err)
	}
	ch, err := ltsm.NewChannel(r.loginPrivKey, serverPubBytes)
	if err != nil {
		return "", err
	}
	hashBytes, err := ch.GenerateConfirmHash(encKeyChainBytes)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(hashBytes), nil
}

func generateLoginPIN() (string, error) {
	const limit uint32 = 4_294_000_000
	var nbuf [4]byte
	for {
		if _, err := rand.Read(nbuf[:]); err != nil {
			return "", fmt.Errorf("failed to generate pin: %w", err)
		}
		n := binary.BigEndian.Uint32(nbuf[:])
		if n < limit {
			return fmt.Sprintf("%06d", n%1_000_000), nil
		}
	}
}

func normalizeServerPublicKeyB64(serverPubB64 string) (string, error) {
	serverRaw, err := base64.StdEncoding.DecodeString(serverPubB64)
	if err != nil {
		return "", fmt.Errorf("invalid server public key: %w", err)
	}
	if len(serverRaw) < 32 {
		return "", fmt.Errorf("invalid server public key length: %d", len(serverRaw))
	}
	if len(serverRaw) > 32 {
		serverRaw = serverRaw[len(serverRaw)-32:]
	}
	return base64.StdEncoding.EncodeToString(serverRaw), nil
}

func NormalizePeerPublicKeyB64(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty peer public key")
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.RawURLEncoding,
	}
	var decoded []byte
	for _, enc := range encodings {
		if b, err := enc.DecodeString(raw); err == nil && len(b) > 0 {
			decoded = b
			break
		}
	}
	if decoded == nil {
		if b, err := hex.DecodeString(raw); err == nil && len(b) > 0 {
			decoded = b
		}
	}
	if decoded == nil {
		preview := raw
		if len(preview) > 8 {
			preview = preview[:8]
		}
		return "", fmt.Errorf("cannot decode peer public key (starts with %q): tried base64 std/url/raw, hex", preview)
	}
	if len(decoded) < 32 {
		return "", fmt.Errorf("peer public key too short: got %d bytes, need 32", len(decoded))
	}
	if len(decoded) > 32 {
		decoded = decoded[len(decoded)-32:]
	}
	return base64.StdEncoding.EncodeToString(decoded), nil
}

func buildLoginSecret(pin string, publicKey []byte) (string, error) {
	if len(publicKey) != 32 {
		return "", fmt.Errorf("invalid login public key length: got %d, want 32", len(publicKey))
	}
	aesKey := sha256.Sum256([]byte(pin))
	block, err := aes.NewCipher(aesKey[:])
	if err != nil {
		return "", fmt.Errorf("failed to create aes cipher: %w", err)
	}
	secret := make([]byte, 32)
	block.Encrypt(secret[:16], publicKey[:16])
	block.Encrypt(secret[16:], publicKey[16:])
	return base64.StdEncoding.EncodeToString(secret), nil
}
