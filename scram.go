package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
)

// scram is the client side of SCRAM-SHA-256 (RFC 7677), the default password
// sign-in since Postgres 14. The password itself is never sent.
type scram struct {
	password, nonce string
	firstBare       string
	serverSignature []byte
}

func (s *scram) first() string {
	s.firstBare = "n=,r=" + s.nonce
	return "n,," + s.firstBare
}

func (s *scram) final(serverFirst string) (string, error) {
	var nonce, salt64 string
	rounds := 0
	for _, part := range strings.Split(serverFirst, ",") {
		key, value, _ := strings.Cut(part, "=")
		switch key {
		case "r":
			nonce = value
		case "s":
			salt64 = value
		case "i":
			rounds, _ = strconv.Atoi(value)
		}
	}
	salt, err := base64.StdEncoding.DecodeString(salt64)
	if err != nil || rounds < 1 || !strings.HasPrefix(nonce, s.nonce) || nonce == s.nonce {
		return "", errors.New("sign-in reply from the server is not valid")
	}
	salted, err := pbkdf2.Key(sha256.New, s.password, salt, rounds, sha256.Size)
	if err != nil {
		return "", err
	}
	withoutProof := "c=biws,r=" + nonce
	signed := s.firstBare + "," + serverFirst + "," + withoutProof
	clientKey := sign(salted, "Client Key")
	stored := sha256.Sum256(clientKey)
	proof := sign(stored[:], signed)
	for i := range proof {
		proof[i] ^= clientKey[i]
	}
	s.serverSignature = sign(sign(salted, "Server Key"), signed)
	return withoutProof + ",p=" + base64.StdEncoding.EncodeToString(proof), nil
}

// verify checks that the server knew the password too.
func (s *scram) verify(serverFinal string) error {
	got, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(serverFinal, "v="))
	if err != nil || len(s.serverSignature) == 0 || !hmac.Equal(got, s.serverSignature) {
		return errors.New("server could not prove it knows the password")
	}
	return nil
}

func sign(key []byte, text string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(text))
	return h.Sum(nil)
}
