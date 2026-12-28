// SPDX-License-Identifier: Apache-2.0

// Package sealed 用主密钥加密凭据和引擎密钥。主密钥只放在控制节点的数据目录里。
package sealed

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Box 用 AES-256-GCM 加解密。
type Box struct {
	aead cipher.AEAD
	key  []byte
}

// LoadOrCreate 读取主密钥；mayCreate 为假且文件不存在时报错，避免丢失主密钥后悄悄换新的。
func LoadOrCreate(dir string, mayCreate bool) (*Box, error) {
	path := filepath.Join(dir, "master.key")
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if !mayCreate {
			return nil, fmt.Errorf("找不到凭据主密钥 %s，但数据库里已有加密的凭据；请从备份恢复这个文件", path)
		}
		key = make([]byte, 32)
		_, _ = rand.Read(key)
		if err = os.MkdirAll(dir, 0o700); err == nil {
			err = os.WriteFile(path, key, 0o600)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("凭据主密钥 %s 长度不对", path)
	}
	return newBox(key)
}

func newBox(key []byte) (*Box, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	a, err := cipher.NewGCM(b)
	return &Box{a, key}, err
}

// From 用别处的一段随机秘密推出密钥，例如网关令牌。没有那段秘密就解不开。
func From(secret []byte, label string) (*Box, error) {
	return newBox((&Box{key: secret}).Derive(label))
}

// Derive 推出一把别的用途的密钥。主密钥不变，它就不变。
func (b *Box) Derive(label string) []byte {
	m := hmac.New(sha256.New, b.key)
	m.Write([]byte("yaihub derive " + label))
	return m.Sum(nil)
}

// Seal 加密；label 绑定用途，密文挪作他用时解不开。
func (b *Box) Seal(label, plain string) []byte {
	nonce := make([]byte, b.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return b.aead.Seal(nonce, nonce, []byte(plain), []byte(label))
}

// Open 解密。
func (b *Box) Open(label string, data []byte) (string, error) {
	n := b.aead.NonceSize()
	if len(data) < n {
		return "", errors.New("密文过短")
	}
	p, err := b.aead.Open(nil, data[:n], data[n:], []byte(label))
	if err != nil {
		return "", fmt.Errorf("解密 %s 失败，主密钥可能与数据库不匹配：%w", label, err)
	}
	return string(p), nil
}
