// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"filippo.io/age"
)

// 加密用 age 格式（https://age-encryption.org）：平台只有公钥，只能加密；没有 yaihub 时，也能用 age 自己解开。
const ageMagic = "age-encryption.org/"

// CheckKey 核对公钥。
func CheckKey(public string) (age.Recipient, error) {
	public = strings.TrimSpace(public)
	if strings.HasPrefix(strings.ToUpper(public), "AGE-SECRET-KEY-") {
		return nil, errors.New("这是私钥，不能填在这里。请填 age1 开头的公钥；这把私钥已经发出来过，最好重新生成一对")
	}
	rs, err := age.ParseRecipients(strings.NewReader(public)) //nolint:staticcheck // 两种公钥都收，见 NewKey
	if err != nil || len(rs) != 1 {
		return nil, errors.New("公钥应是 age1 开头的一行，用 yaihub backup key 生成")
	}
	return rs[0], nil
}

// Encrypt 让 write 写出的内容用公钥加密后写进 out。
func Encrypt(out io.Writer, public string, write func(io.Writer) error) error {
	r, err := CheckKey(public)
	if err != nil {
		return err
	}
	w, err := age.Encrypt(out, r)
	if err != nil {
		return err
	}
	if err := write(w); err != nil {
		return err
	}
	return w.Close()
}

// Open 解开备份。没有加密的原样返回；加密了的，key 是私钥文件的内容。
func Open(in io.Reader, key io.Reader) (io.Reader, error) {
	b := bufio.NewReader(in)
	if head, _ := b.Peek(len(ageMagic)); string(head) != ageMagic {
		return b, nil
	}
	if key == nil {
		return nil, errors.New("这个备份加密过，请用 --key 指定私钥文件")
	}
	ids, err := age.ParseIdentities(key)
	if err != nil {
		return nil, fmt.Errorf("私钥文件不对，里面应有 AGE-SECRET-KEY- 开头的一行：%w", err)
	}
	r, err := age.Decrypt(b, ids...)
	var none *age.NoIdentityMatchError
	if errors.As(err, &none) {
		return nil, errors.New("这把私钥解不开这个备份：它是用另一把公钥加密的")
	}
	if err != nil {
		return nil, fmt.Errorf("备份文件损坏：%w", err)
	}
	return r, nil
}

// NewKey 生成一对密钥。file 是私钥文件的内容，和 age-keygen 写的一样。
// 用短的 X25519：一行填得下，旧版本的 age 也解得开。抗量子的公钥有两千个字符，要用时自己拿 age-keygen -pq 生成。
func NewKey(now time.Time) (file, public string, err error) {
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // 见上面
	if err != nil {
		return "", "", err
	}
	public = id.Recipient().String()
	return fmt.Sprintf("# created: %s\n# public key: %s\n%s\n", now.Format(time.RFC3339), public, id), public, nil
}

// Drill 让恢复出来的这一套只用来演练：不推送、不外送日志、不定时备份，不会惊动真的那一套。
const Drill = `UPDATE cluster SET settings=settings - 'channels' - 'logSinks' - 'backup'`
