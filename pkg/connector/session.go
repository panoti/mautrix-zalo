package connector

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"

	zca "github.com/panoti/zca-go"
)

func newSeal(key string) (cipher.AEAD, error) {
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("network.session_key must be 64 hexadecimal characters: openssl rand -hex 32")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func sealSession(seal cipher.AEAD, credentials zca.Credentials) ([]byte, error) {
	data, err := json.Marshal(credentials)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, seal.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return seal.Seal(nonce, nonce, data, nil), nil
}

func openSession(seal cipher.AEAD, sealed []byte) (credentials zca.Credentials, err error) {
	if len(sealed) < seal.NonceSize() {
		return credentials, errors.New("no saved session")
	}
	data, err := seal.Open(nil, sealed[:seal.NonceSize()], sealed[seal.NonceSize():], nil)
	if err != nil {
		return credentials, errors.New("the saved session can't be read: another session_key?")
	}
	return credentials, json.Unmarshal(data, &credentials)
}
