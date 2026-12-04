package config

import (
	"bufio"
	"bytes"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

func Digest(value string) string {
	h := sha256.Sum256([]byte(value))
	return hex.EncodeToString(h[:])
}

type PasswordHash struct {
	rounds    int
	salt, key []byte
}

func ParsePasswordHash(encoded string) (PasswordHash, error) {
	invalid := errors.New("invalid admin_password_hash")
	p := strings.Split(encoded, "$")
	if len(p) != 4 || p[0] != "pbkdf2-sha256" {
		return PasswordHash{}, invalid
	}
	n, err := strconv.ParseUint(p[1], 10, 32)
	if err != nil || n < 100000 || n > 10000000 {
		return PasswordHash{}, invalid
	}
	enc := base64.RawStdEncoding.Strict()
	salt, err := enc.DecodeString(p[2])
	if err != nil || len(salt) != 16 || enc.EncodeToString(salt) != p[2] {
		return PasswordHash{}, invalid
	}
	key, err := enc.DecodeString(p[3])
	if err != nil || len(key) != 32 || enc.EncodeToString(key) != p[3] {
		return PasswordHash{}, invalid
	}
	return PasswordHash{int(n), salt, key}, nil
}

func (p PasswordHash) Matches(password string) bool {
	got, err := pbkdf2.Key(sha256.New, password, p.salt, p.rounds, 32)
	return err == nil && subtle.ConstantTimeCompare(got, p.key) == 1
}

func HashPassword(input io.Reader) (string, error) {
	line, err := bufio.NewReaderSize(input, 4097).ReadSlice('\n')
	if (err != nil && err != io.EOF) || len(line) > 4096 {
		return "", errors.New("cannot read password line (4 KiB maximum)")
	}
	line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
	return GeneratePasswordHash(string(line))
}

func GeneratePasswordHash(password string) (string, error) {
	if !utf8.ValidString(password) || utf8.RuneCountInString(password) < 10 {
		return "", errors.New("password must contain at least 10 Unicode characters")
	}
	var salt [16]byte
	rand.Read(salt[:])
	key, err := pbkdf2.Key(sha256.New, password, salt[:], 600000, 32)
	if err != nil {
		return "", errors.New("cannot derive password hash")
	}
	enc := base64.RawStdEncoding
	return fmt.Sprintf("pbkdf2-sha256$600000$%s$%s", enc.EncodeToString(salt[:]), enc.EncodeToString(key)), nil
}
