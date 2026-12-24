// SPDX-License-Identifier: Apache-2.0

package launch

import "github.com/moby/moby/client"

// OneShot 包装一次性容器的创建参数，让它也能显示等价命令。secrets 是要隐藏的值和它的显示名。
func OneShot(o client.ContainerCreateOptions, secrets map[string]string) *Container {
	c := &Container{Options: o}
	for v, label := range secrets {
		if v != "" {
			c.secrets = append(c.secrets, secret{v, label})
		}
	}
	return c
}
