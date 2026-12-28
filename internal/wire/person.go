// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// PersonPrefix 是体验页身份证明的开头。
const PersonPrefix = "yp-"

// Person 是控制面替体验页的请求写的身份证明：谁在用，能调用哪些项目的服务。网关按它放行、限流和记用量。
type Person struct {
	Name     string   `json:"n"`
	Projects []string `json:"p"` // nil 表示全部项目
	Expires  int64    `json:"e"` // Unix 秒
}

func personMAC(key []byte, payload string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("yaihub playground person\n" + payload)) // 开头不同，和用同一把密钥签的短期令牌不能互相冒充
	return m.Sum(nil)
}

// SignPerson 签一份身份证明。
func SignPerson(key []byte, p Person) string {
	b, _ := json.Marshal(p)
	s := base64.RawURLEncoding.EncodeToString(b)
	return PersonPrefix + s + "." + base64.RawURLEncoding.EncodeToString(personMAC(key, s))
}

// OpenPerson 核对身份证明。签名不对、过期、没有名字的都不认。
func OpenPerson(key []byte, token string, now time.Time) (p Person, ok bool) {
	body, found := strings.CutPrefix(token, PersonPrefix)
	s, mac, dot := strings.Cut(body, ".")
	got, err := base64.RawURLEncoding.Strict().DecodeString(mac)
	if !found || !dot || err != nil || len(key) == 0 || !hmac.Equal(got, personMAC(key, s)) {
		return Person{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(b, &p) != nil || p.Name == "" || now.Unix() >= p.Expires {
		return Person{}, false
	}
	return p, true
}

const personKey = "playground/"

// PersonKeyID 是体验页里某个人的请求在用量和请求记录里的密钥编号。
func PersonKeyID(name string) string { return personKey + name }

// PersonOf 从密钥编号里取出体验页的使用人；不是体验页的返回空。
func PersonOf(keyID string) string {
	name, _ := strings.CutPrefix(keyID, personKey)
	if name == keyID {
		return ""
	}
	return name
}
