// Package configbundle 把网关配置打包成一个加密文件，在多台机器之间搬迁：
// 个人部署没有同步服务，Mac、服务器和迷你主机各有一份 providers.yaml 与 .env，
// 手工复制既慢又容易漂移。
//
// 文件格式（全部明文头只用于自描述，不含任何机密）：
//
//	magic "EGCFG"(5) | version(1) | salt(16) | scryptN(4, 大端) | nonce(24) | ciphertext+tag
//
// 密钥由口令经 scrypt 派生，加密为 XChaCha20-Poly1305，明文头作为附加认证数据：
// 改动版本号或 scrypt 参数会让解密失败，而不是悄悄换一套弱参数。
package configbundle

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/scrypt"
)

// FormatVersion 是当前加密包的格式版本。
const FormatVersion = 1

// scrypt 参数：N=32768 约占 32 MB 内存，单次派生在一百毫秒量级，足以让离线爆破
// 一个像样的口令变得不划算，又不至于让命令行卡顿。
const (
	scryptN     = 1 << 15
	scryptR     = 8
	scryptP     = 1
	keyLength   = 32
	saltLength  = 16
	nonceLength = 24
	headerLen   = 5 + 1 + saltLength + 4
)

var (
	magic = []byte("EGCFG")

	// ErrDecrypt 是解密失败的统一说法：不区分「口令错误」与「文件损坏」，避免
	// 给爆破者额外的判断依据。
	ErrDecrypt = errors.New("unable to decrypt config bundle: wrong passphrase or corrupted file")
)

// Bundle 是解密后的配置包。Files 的键是相对配置目录的文件名。
type Bundle struct {
	ExportedAt time.Time
	Files      map[string]string
}

type document struct {
	Version    int               `json:"version"`
	ExportedAt string            `json:"exported_at"`
	Files      map[string]string `json:"files"`
}

// Encrypt 把文件内容加密成配置包。passphrase 为空时拒绝：空口令的加密包只是伪装。
func Encrypt(files map[string]string, exportedAt time.Time, passphrase string) ([]byte, error) {
	if passphrase == "" {
		return nil, errors.New("passphrase must not be empty")
	}
	payload, err := json.Marshal(document{
		Version:    FormatVersion,
		ExportedAt: exportedAt.UTC().Format(time.RFC3339),
		Files:      files,
	})
	if err != nil {
		return nil, err
	}
	salt := make([]byte, saltLength)
	nonce := make([]byte, nonceLength)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	key, err := scrypt.Key([]byte(passphrase), salt, scryptN, scryptR, scryptP, keyLength)
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	header := make([]byte, 0, headerLen)
	header = append(header, magic...)
	header = append(header, FormatVersion)
	header = append(header, salt...)
	header = binary.BigEndian.AppendUint32(header, scryptN)
	return aead.Seal(append(header, nonce...), nonce, payload, header), nil
}

// Decrypt 校验并解密配置包。
func Decrypt(data []byte, passphrase string) (Bundle, error) {
	if passphrase == "" {
		return Bundle{}, errors.New("passphrase must not be empty")
	}
	if len(data) < headerLen+nonceLength || string(data[:len(magic)]) != string(magic) {
		return Bundle{}, ErrDecrypt
	}
	if data[5] != FormatVersion {
		return Bundle{}, fmt.Errorf("unsupported config bundle version %d (this build reads version %d)", data[5], FormatVersion)
	}
	salt := data[6 : 6+saltLength]
	n := binary.BigEndian.Uint32(data[6+saltLength : headerLen])
	if n != scryptN {
		return Bundle{}, fmt.Errorf("unsupported config bundle scrypt cost %d", n)
	}
	key, err := scrypt.Key([]byte(passphrase), salt, int(n), scryptR, scryptP, keyLength)
	if err != nil {
		return Bundle{}, err
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return Bundle{}, err
	}
	nonce := data[headerLen : headerLen+nonceLength]
	payload, err := aead.Open(nil, nonce, data[headerLen+nonceLength:], data[:headerLen])
	if err != nil {
		return Bundle{}, ErrDecrypt
	}
	var doc document
	if err := json.Unmarshal(payload, &doc); err != nil || doc.Version != FormatVersion {
		return Bundle{}, ErrDecrypt
	}
	exportedAt, err := time.Parse(time.RFC3339, doc.ExportedAt)
	if err != nil {
		return Bundle{}, ErrDecrypt
	}
	if doc.Files == nil {
		doc.Files = map[string]string{}
	}
	return Bundle{ExportedAt: exportedAt, Files: doc.Files}, nil
}
