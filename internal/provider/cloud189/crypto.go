package cloud189

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	mathrand "math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultSliceSize int64 = 10 * 1024 * 1024 // 10 MiB

// clientSuffix builds the standard 189PC client identification query parameters.
func clientSuffix() map[string]string {
	return map[string]string{
		"clientType": clientPC,
		"version":    clientVersion,
		"channelId":  channelID,
		"rand":       fmt.Sprintf("%d_%d", mathrand.Int64N(1e5), mathrand.Int64N(1e10)),
	}
}

// signatureOfHmac computes the 189PC HMAC-SHA1 request signature in uppercase hex.
func signatureOfHmac(sessionSecret, sessionKey, operate, fullURL, dateOfGMT, encParams string) string {
	urlPath := extractURLPath(fullURL)
	data := fmt.Sprintf("SessionKey=%s&Operate=%s&RequestURI=%s&Date=%s", sessionKey, operate, urlPath, dateOfGMT)
	if encParams != "" {
		data += fmt.Sprintf("&params=%s", encParams)
	}
	mac := hmac.New(sha1.New, []byte(sessionSecret))
	_, _ = mac.Write([]byte(data))
	return strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))
}

func extractURLPath(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if u.Path == "" {
		return "/"
	}
	return u.Path
}

// rsaEncrypt encrypts origData with the given PEM-encoded PKIX RSA public key
// using PKCS#1 v1.5 and returns uppercase hex.
func rsaEncrypt(publicKeyPEM, origData string) (string, error) {
	block, _ := pem.Decode([]byte(publicKeyPEM))
	if block == nil {
		return "", errors.New("cloud189: failed to decode RSA public key PEM")
	}
	pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("cloud189: parse RSA public key: %w", err)
	}
	pubKey, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("cloud189: public key is not RSA")
	}
	encrypted, err := rsa.EncryptPKCS1v15(rand.Reader, pubKey, []byte(origData))
	if err != nil {
		return "", fmt.Errorf("cloud189: RSA encrypt: %w", err)
	}
	return strings.ToUpper(hex.EncodeToString(encrypted)), nil
}

// aesECBEncrypt encrypts plaintext with AES-ECB + PKCS#7 padding and returns uppercase hex.
func aesECBEncrypt(plaintext, key string) (string, error) {
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", fmt.Errorf("cloud189: init AES-ECB cipher: %w", err)
	}
	bs := block.BlockSize()
	padded := pkcs7Pad([]byte(plaintext), bs)
	out := make([]byte, len(padded))
	for off := 0; off < len(padded); off += bs {
		block.Encrypt(out[off:off+bs], padded[off:off+bs])
	}
	return strings.ToUpper(hex.EncodeToString(out)), nil
}

// aesECBDecrypt decrypts uppercase/lowercase hex AES-ECB + PKCS#7 ciphertext.
func aesECBDecrypt(hexCipher, key string) (string, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexCipher))
	if err != nil {
		return "", fmt.Errorf("cloud189: decode AES-ECB hex: %w", err)
	}
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", fmt.Errorf("cloud189: init AES-ECB cipher: %w", err)
	}
	bs := block.BlockSize()
	if len(raw) == 0 || len(raw)%bs != 0 {
		return "", errors.New("cloud189: invalid AES-ECB ciphertext length")
	}
	out := make([]byte, len(raw))
	for off := 0; off < len(raw); off += bs {
		block.Decrypt(out[off:off+bs], raw[off:off+bs])
	}
	unpadded, err := pkcs7Unpad(out, bs)
	if err != nil {
		return "", err
	}
	return string(unpadded), nil
}

// aesCBCEncrypt encrypts plaintext with AES-CBC + PKCS#7 padding and returns uppercase hex.
func aesCBCEncrypt(plaintext, key, iv string) (string, error) {
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", fmt.Errorf("cloud189: init AES-CBC cipher: %w", err)
	}
	bs := block.BlockSize()
	if len(iv) != bs {
		return "", fmt.Errorf("cloud189: invalid AES-CBC IV length %d (want %d)", len(iv), bs)
	}
	padded := pkcs7Pad([]byte(plaintext), bs)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(iv)).CryptBlocks(out, padded)
	return strings.ToUpper(hex.EncodeToString(out)), nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padding := blockSize - len(data)%blockSize
	padText := bytes.Repeat([]byte{byte(padding)}, padding)
	out := make([]byte, 0, len(data)+padding)
	out = append(out, data...)
	out = append(out, padText...)
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("cloud189: invalid PKCS#7 padded length")
	}
	padLen := int(data[len(data)-1])
	if padLen == 0 || padLen > blockSize || padLen > len(data) {
		return nil, errors.New("cloud189: invalid PKCS#7 padding byte")
	}
	for i := len(data) - padLen; i < len(data); i++ {
		if int(data[i]) != padLen {
			return nil, errors.New("cloud189: corrupted PKCS#7 padding")
		}
	}
	return data[:len(data)-padLen], nil
}

// newUUIDv4 generates a standards-compliant random UUID v4 using crypto/rand.
func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func httpDateNow() string {
	return time.Now().UTC().Format(http.TimeFormat)
}

func unixMillisNow() int64 {
	return time.Now().UTC().UnixMilli()
}

// calcSliceSize computes the mandatory 189PC upload slice size for a given file size.
// Rules match OpenList/189pc CAS specification:
//   - <= 999 * 10 MiB: 10 MiB
//   - <= 999 * 20 MiB: 20 MiB
//   - >  999 * 20 MiB: max(ceil(size / 1999 / 10 MiB), 5) * 10 MiB (50 MiB, 60 MiB, ...)
func calcSliceSize(size int64) int64 {
	if size > defaultSliceSize*2*999 {
		units := int64(math.Ceil(float64(size) / 1999.0 / float64(defaultSliceSize)))
		if units < 5 {
			units = 5
		}
		return units * defaultSliceSize
	}
	if size > defaultSliceSize*999 {
		return defaultSliceSize * 2
	}
	return defaultSliceSize
}

// parseHeaderKV parses 189PC requestHeader strings of the form "Key1=Val1&Key2=Val2".
func parseHeaderKV(raw string) map[string]string {
	headers := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return headers
	}
	for _, pair := range strings.Split(raw, "&") {
		if k, v, found := strings.Cut(pair, "="); found {
			k = strings.TrimSpace(k)
			if k != "" {
				headers[k] = v
			}
		}
	}
	return headers
}

func md5HexUpper(data []byte) string {
	sum := md5.Sum(data)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func normalizeMD5Lower(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 32 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return ""
		}
	}
	return s
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
