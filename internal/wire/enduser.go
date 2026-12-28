// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode"
)

const (
	// OtherEndUsers 代表一天里超过上限以后、合在一起记的最终用户。EndUser 会去掉控制字符，不会和真的重名。
	OtherEndUsers = "\x01"
	maxEndUser    = 128
)

// EndUser 整理请求里写的最终用户：去掉首尾空白和控制字符，最长 128 个字符。
func EndUser(s string) string {
	if len(s) > 4*maxEndUser { // 一个字符最多 4 个字节，更后面的用不到
		s = s[:4*maxEndUser]
	}
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, s))
	if r := []rune(s); len(r) > maxEndUser {
		s = string(r[:maxEndUser])
	}
	return s
}

// HashEndUser 是最终用户的哈希。手机号这类值一共没有多少个，直接算哈希一试就能还原，所以掺进只有平台知道的密钥。
func HashEndUser(key []byte, s string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil)[:16])
}
