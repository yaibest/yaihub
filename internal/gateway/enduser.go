// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// endUsers 是请求体里可能写着最终用户的几个地方。
type endUsers struct{ safety, user, metadata string }

// endUser 找出请求是替哪个最终用户发的。密钥没有打开统计时，on 为假。
// 值是调用方自己填的，只用来统计，不能用来鉴权或限额。
func (x *exchange) endUser() (name string, on bool) {
	mode := x.who.key.GetEndUsers()
	if mode == pb.EndUsers_END_USERS_UNSPECIFIED {
		return "", false
	}
	from := []string{x.r.Header.Get(headerEndUser), x.endUsers.safety, x.endUsers.user}
	if isMessages(x.r.URL.Path) { // 别的接口的 metadata 由调用方随便写
		from = append(from, x.endUsers.metadata)
	}
	for _, s := range from {
		if name = wire.EndUser(s); name != "" {
			break
		}
	}
	if name != "" && mode == pb.EndUsers_END_USERS_HASH {
		name = wire.HashEndUser(x.cfg.endUserKey, name)
	}
	return name, true
}
