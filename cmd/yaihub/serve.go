// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yaibest/yaihub/internal/backup"
	"github.com/yaibest/yaihub/internal/controlplane"
	"github.com/yaibest/yaihub/internal/gateway"
	"github.com/yaibest/yaihub/internal/objstore"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/web"
)

const defaultData = "/var/lib/yaihub-server"

func init() {
	register(
		command{"server", "[选项]", "运行控制面", runServer},
		command{"gateway", "[选项]", "运行推理网关", runGateway},
		command{"health", "[地址]", "检查本机的控制面或网关是否正常，供容器健康检查使用", runHealth},
		command{"backup", "-o backup.tar.gz [--public-key 公钥]", "备份数据库、CA 和密钥（在控制节点上运行）", runBackup},
		command{"backup key", "[-o backup.key]", "生成一对加密备份用的密钥：公钥填进系统设置，私钥自己保管", runBackupKey},
		command{"restore", "backup.tar.gz [--key backup.key]", "从备份恢复（在控制节点上运行，先停掉控制面）", runRestore},
		command{"reset-password", "[用户名]", "重置密码（在控制节点上运行）", runReset},
	)
}

func logging(format *string) {
	o := &slog.HandlerOptions{Level: slog.LevelInfo}
	if *format == "json" {
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, o)))
	} else {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, o)))
	}
}

func dbFlags(fs *flag.FlagSet) (url, data *string) {
	return fs.String("database", env("YAIHUB_DATABASE", ""), "PostgreSQL 地址（环境变量 YAIHUB_DATABASE）"),
		fs.String("data", env("YAIHUB_DATA", defaultData), "数据目录，存放 CA 和密钥（YAIHUB_DATA）")
}

func runServer(ctx context.Context, fs *flag.FlagSet, args []string) error {
	c := controlplane.Config{Console: web.Console()}
	db, data := dbFlags(fs)
	fs.StringVar(&c.Listen, "listen", env("YAIHUB_LISTEN", ":8080"), "监听地址（YAIHUB_LISTEN）")
	fs.StringVar(&c.PublicURL, "public-url", env("YAIHUB_PUBLIC_URL", ""), "节点和浏览器访问控制面的地址，例如 https://10.0.0.1:8080（YAIHUB_PUBLIC_URL）")
	fs.StringVar(&c.AdvertiseURL, "advertise-url", env("YAIHUB_ADVERTISE_URL", ""), "多个控制面实例时，其他实例、节点和网关直接访问本实例的地址；默认同 --public-url（YAIHUB_ADVERTISE_URL）")
	fs.StringVar(&c.GatewayURL, "gateway-url", env("YAIHUB_GATEWAY_URL", "http://127.0.0.1:8000"), "控制面访问网关的地址，用于体验页（YAIHUB_GATEWAY_URL）")
	fs.StringVar(&c.GatewayPublicURL, "gateway-public-url", env("YAIHUB_GATEWAY_PUBLIC_URL", ""), "调用方访问网关的地址，写进示例代码（YAIHUB_GATEWAY_PUBLIC_URL）")
	fs.StringVar(&c.NodeImage, "node-image", env("YAIHUB_NODE_IMAGE", ""), "节点代理镜像，写进加入命令（YAIHUB_NODE_IMAGE）")
	fs.StringVar(&c.TLSCert, "tls-cert", env("YAIHUB_TLS_CERT", ""), "企业证书；不填时用内部 CA 签发（YAIHUB_TLS_CERT）")
	fs.StringVar(&c.TLSKey, "tls-key", env("YAIHUB_TLS_KEY", ""), "企业证书的私钥（YAIHUB_TLS_KEY）")
	fs.StringVar(&c.MetricsListen, "metrics-listen", env("YAIHUB_METRICS_LISTEN", ":19093"), "Prometheus 指标端点的监听地址（YAIHUB_METRICS_LISTEN）")
	fs.StringVar(&c.VoiceStore, "voice-store", env("YAIHUB_VOICE_STORE", ""), "音色的存放位置，默认在数据目录；对象存储写 s3://桶/前缀?endpoint=https://主机&region=区域，访问密钥用环境变量 YAIHUB_S3_ACCESS_KEY、YAIHUB_S3_SECRET_KEY（YAIHUB_VOICE_STORE）")
	c.S3Keys = objstore.Keys{Access: env("YAIHUB_S3_ACCESS_KEY", ""), Secret: env("YAIHUB_S3_SECRET_KEY", "")}
	logf := fs.String("log-format", env("YAIHUB_LOG_FORMAT", "text"), "日志格式 text 或 json")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	logging(logf)
	c.DatabaseURL, c.DataDir = *db, *data
	switch {
	case c.DatabaseURL == "":
		return errors.New("请用 --database 或 YAIHUB_DATABASE 指定 PostgreSQL 地址")
	case !strings.HasPrefix(c.PublicURL, "https://"):
		return errors.New("请用 --public-url 或 YAIHUB_PUBLIC_URL 指定节点能访问到的控制面地址，以 https:// 开头")
	case (c.TLSCert == "") != (c.TLSKey == ""):
		return errors.New("--tls-cert 和 --tls-key 要同时提供")
	}
	c.PublicURL, c.AdvertiseURL = strings.TrimRight(c.PublicURL, "/"), strings.TrimRight(c.AdvertiseURL, "/")
	if c.AdvertiseURL != "" && !strings.HasPrefix(c.AdvertiseURL, "https://") {
		return errors.New("--advertise-url 应以 https:// 开头")
	}
	s, err := controlplane.New(ctx, c)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.Run(ctx)
}

func runGateway(ctx context.Context, fs *flag.FlagSet, args []string) error {
	var c gateway.Config
	fs.StringVar(&c.ID, "id", env("YAIHUB_GATEWAY_ID", ""), "实例名，默认主机名（YAIHUB_GATEWAY_ID）")
	fs.StringVar(&c.Listen, "listen", env("YAIHUB_LISTEN", ":8000"), "监听地址（YAIHUB_LISTEN）")
	fs.StringVar(&c.Server, "server", env("YAIHUB_SERVER", ""), "控制面地址；多个实例用逗号分隔（YAIHUB_SERVER）")
	fs.StringVar(&c.CAFile, "ca", env("YAIHUB_CA_FILE", ""), "控制面的 CA 证书（YAIHUB_CA_FILE）")
	fs.StringVar(&c.TokenFile, "token-file", env("YAIHUB_TOKEN_FILE", ""), "网关令牌文件（YAIHUB_TOKEN_FILE）")
	fs.StringVar(&c.DataDir, "data", env("YAIHUB_DATA", "/var/lib/yaihub-gateway"), "存放快照和未上传用量的目录（YAIHUB_DATA）")
	fs.StringVar(&c.TLSCert, "tls-cert", env("YAIHUB_TLS_CERT", ""), "对外证书；不填时提供 HTTP（YAIHUB_TLS_CERT）")
	fs.StringVar(&c.TLSKey, "tls-key", env("YAIHUB_TLS_KEY", ""), "对外证书的私钥（YAIHUB_TLS_KEY）")
	fs.StringVar(&c.MetricsListen, "metrics-listen", env("YAIHUB_METRICS_LISTEN", ":19092"), "Prometheus 指标端点的监听地址（YAIHUB_METRICS_LISTEN）")
	fs.StringVar(&c.Pool, "pool", env("YAIHUB_GATEWAY_POOL", ""), "只服务这个资源池；不填时服务全部（YAIHUB_GATEWAY_POOL）")
	logf := fs.String("log-format", env("YAIHUB_LOG_FORMAT", "text"), "日志格式 text 或 json")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	logging(logf)
	if c.Server == "" || c.CAFile == "" || c.TokenFile == "" {
		return errors.New("--server、--ca、--token-file 都要提供；后两个文件在控制面数据目录的 gateway/ 下")
	}
	return gateway.Run(ctx, c)
}

func runHealth(ctx context.Context, fs *flag.FlagSet, args []string) error {
	pos, err := parse(fs, args, 0, 1)
	if err != nil {
		return err
	}
	u := "https://127.0.0.1:8080"
	if len(pos) == 1 {
		u = pos[0]
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(u, "/")+"/healthz", nil)
	if err != nil {
		return err
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // 只看本机进程是否在应答
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func openDB(ctx context.Context, url string) (*store.DB, error) {
	if url == "" {
		return nil, errors.New("请用 --database 或 YAIHUB_DATABASE 指定 PostgreSQL 地址")
	}
	return store.Open(ctx, url, 10*time.Second)
}

func runBackup(ctx context.Context, fs *flag.FlagSet, args []string) error {
	url, data := dbFlags(fs)
	out := fs.String("o", "", "输出文件；- 表示标准输出")
	key := fs.String("public-key", "", "用这把公钥加密；没有私钥的人解不开")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *key != "" {
		if _, err := backup.CheckKey(*key); err != nil {
			return err
		}
	}
	if *out == "" {
		return errUsage
	}
	db, err := openDB(ctx, *url)
	if err != nil {
		return err
	}
	defer db.Close()
	write := func(w io.Writer) error { return backup.Create(ctx, db, *data, w) }
	if *key != "" {
		plain := write
		write = func(w io.Writer) error { return backup.Encrypt(w, *key, plain) }
	}
	if *out == "-" {
		if err := write(os.Stdout); err != nil {
			return err
		}
		return backup.Done(ctx, db)
	}
	// 先写临时文件，成功后再改名，不会留下半个备份。
	f, err := os.CreateTemp(filepath.Dir(*out), ".yaihub-backup-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err := errors.Join(write(f), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), *out); err != nil {
		return err
	}
	if err := backup.Done(ctx, db); err != nil {
		return err
	}
	if *key != "" {
		fmt.Fprintf(os.Stderr, "已加密备份到 %s\n恢复时要用私钥。\n", *out)
		return nil
	}
	fmt.Fprintf(os.Stderr, "已备份到 %s\n这个文件里有解开所有凭据的密钥，请像保管密码一样保管。\n", *out)
	return nil
}

func runBackupKey(_ context.Context, fs *flag.FlagSet, args []string) error {
	out := fs.String("o", "", "私钥存到这个文件；不写就输出到屏幕")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	file, public, err := backup.NewKey(time.Now())
	if err != nil {
		return err
	}
	if *out == "" {
		fmt.Print(file)
	} else {
		f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // 不覆盖：旧备份还要用旧的私钥
		if err != nil {
			return err
		}
		_, err = f.WriteString(file)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "公钥：%s\n把公钥填进“系统设置 → 备份”。私钥不要放在控制节点上；丢了它，备份就解不开了。\n", public)
	return nil
}

func runRestore(ctx context.Context, fs *flag.FlagSet, args []string) error {
	url, data := dbFlags(fs)
	force := fs.Bool("force", false, "覆盖已有的数据库和数据目录")
	keyFile := fs.String("key", "", "备份加密过时，私钥文件的路径")
	drill := fs.Bool("drill", false, "只是演练：恢复后不推送、不外送日志、不定时备份，不会惊动真的那一套")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	var in io.Reader = os.Stdin
	if pos[0] != "-" {
		f, err := os.Open(pos[0])
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	var key io.Reader
	if *keyFile != "" {
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return err
		}
		key = bytes.NewReader(b)
	}
	in, err = backup.Open(in, key)
	if err != nil {
		return err
	}
	db, err := openDB(ctx, *url)
	if err != nil {
		return err
	}
	defer db.Close()
	m, err := backup.Restore(ctx, db, *data, in, *force)
	if err != nil {
		return err
	}
	if *drill {
		if _, err := db.Exec(ctx, backup.Drill); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "已恢复 %s（版本 %s）的备份。现在可以启动控制面。\n备份之后新建的副本容器会保留并在事件里列出，确认不需要后再清理。\n", m.Time.Local().Format("2006-01-02 15:04"), m.Version)
	return nil
}

func runReset(ctx context.Context, fs *flag.FlagSet, args []string) error {
	url, _ := dbFlags(fs)
	pos, err := parse(fs, args, 0, 1)
	if err != nil {
		return err
	}
	name := controlplane.AdminUser
	if len(pos) == 1 {
		name = pos[0]
	}
	db, err := openDB(ctx, *url)
	if err != nil {
		return err
	}
	defer db.Close()
	p, err := controlplane.ResetPassword(ctx, db, name)
	if err != nil {
		return err
	}
	fmt.Printf("用户 %s 的临时密码：%s\n首次登录后必须修改。\n", name, p)
	return nil
}
