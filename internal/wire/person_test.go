// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPerson(t *testing.T) { // 2-L1
	key, now := []byte("k"), time.Unix(1000, 0)
	who := Person{Name: "ruby", Projects: []string{"red"}, Expires: 1060}
	token := SignPerson(key, who)
	got, ok := OpenPerson(key, token, now)
	if !ok || got.Name != "ruby" || !slices.Equal(got.Projects, who.Projects) {
		t.Fatalf("%v %+v", ok, got)
	}
	if got, ok := OpenPerson(key, SignPerson(key, Person{Name: "admin", Expires: 1060}), now); !ok || got.Projects != nil {
		t.Errorf("管理员不限项目：%v %+v", ok, got)
	}
	if got, ok := OpenPerson(key, SignPerson(key, Person{Name: "new", Projects: []string{}, Expires: 1060}), now); !ok || got.Projects == nil {
		t.Errorf("没有加入项目的人不能变成不限项目：%v %+v", ok, got)
	}
	body, mac, _ := strings.Cut(token, ".")
	other, _, _ := strings.Cut(SignPerson(key, Person{Name: "ruby", Expires: 1060}), ".")
	for name, bad := range map[string]string{"空": "", "没有签名": body, "换了内容": other + "." + mac, "换了密钥": SignPerson([]byte("x"), who), "没有名字": SignPerson(key, Person{Expires: 1060}), "没有开头": strings.TrimPrefix(token, PersonPrefix)} {
		if _, ok := OpenPerson(key, bad, now); ok {
			t.Errorf("%s 也认了", name)
		}
	}
	if _, ok := OpenPerson(key, token, time.Unix(1060, 0)); ok {
		t.Error("过期的也认了")
	}
	if _, ok := OpenPerson(nil, SignPerson(nil, who), now); ok {
		t.Error("网关还没有密钥时不能认")
	}
	if PersonOf(PersonKeyID("ruby")) != "ruby" || PersonOf("abc123") != "" || PersonOf("internal") != "" {
		t.Error("密钥编号和名字换算不对")
	}
}
