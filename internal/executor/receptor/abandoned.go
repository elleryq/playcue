package receptor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/ansible/receptor/pkg/certificates"
	"github.com/ansible/receptor/pkg/netceptor"
	"github.com/golang-jwt/jwt/v4"
)

// maxReply 是 control service 一行回應的上限。
const maxReply = 64 << 10

// validID 回報 id 能不能當作 unit ID：receptor 只認得英文字母與數字，它也是目錄名稱。
func validID(id string) bool {
	return id != "" && strings.IndexFunc(id, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	}) < 0
}

// isUnknownUnit 回報 err 是不是 receptor 找不到 unit 的錯誤（上游沒有匯出可以比對的錯誤）。
func isUnknownUnit(err error) bool { return strings.Contains(err.Error(), "unknown work unit") }

// ReleaseAbandoned 停止並釋放執行節點 node 上、由已經失效的行程送出的 unit（ADR 0048）。unit 已不存在時也視為
// 成功；連不上執行節點或它拒絕時回傳錯誤，由呼叫端稍後再試。
//
// 直接使用執行節點的 control service，不在本機建立 unit：workceptor 的 release 連不上時會在背景一直重試，重複
// 呼叫會累積，它的 force release 又無法得知執行節點是否真的釋放了。
func (n *Node) ReleaseAbandoned(ctx context.Context, node, unitID string) (err error) {
	if err := n.stopErr(); err != nil {
		return err
	}
	if !validID(unitID) {
		return fmt.Errorf("receptor: invalid unit id %q", unitID)
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("receptor: release abandoned unit %s on %s: %w", unitID, node, err)
		}
	}()
	tlsConfig, err := n.nc.GetClientTLSConfig(tlsClientName, node, netceptor.ExpectedHostnameTypeReceptor)
	if err != nil {
		return err
	}
	conn, err := n.nc.DialContext(ctx, node, "control", tlsConfig)
	if err != nil {
		return err
	}
	closeConn := func() { _ = conn.CloseConnection() }
	defer closeConn()
	// 讀寫不接受 ctx，結束時關閉連線讓它們返回。
	defer context.AfterFunc(ctx, closeConn)()
	err = n.requestRelease(conn, node, unitID)
	if ctx.Err() != nil {
		return errors.Join(context.Cause(ctx), err)
	}
	return err
}

func (n *Node) requestRelease(conn net.Conn, node, unitID string) error {
	// 每行開始前重設上限。
	limited := &io.LimitedReader{R: conn}
	r := bufio.NewReader(limited)
	readLine := func() (string, error) {
		limited.N = maxReply
		line, err := r.ReadString('\n')
		return strings.TrimSpace(line), err
	}
	hello, err := readLine()
	if err != nil {
		return err
	}
	if !strings.Contains(hello, node) {
		return errors.New("unexpected greeting from the control service")
	}
	signature, err := n.sign(node)
	if err != nil {
		return err
	}
	req, err := json.Marshal(map[string]string{
		"command": "work", "subcommand": "release", "unitid": unitID, "signature": signature,
	})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return err
	}
	reply, err := readLine()
	if err != nil {
		return err
	}
	if msg, ok := strings.CutPrefix(reply, "ERROR:"); ok {
		if err := errors.New(strings.TrimSpace(msg)); !isUnknownUnit(err) {
			return err
		}
		return nil
	}
	// {"released": "<unit ID>"}；"release pending" 等其他回應不算確認。
	var result map[string]any
	if err := json.Unmarshal([]byte(reply), &result); err != nil || result["released"] == nil {
		return errors.New("unexpected reply from the control service")
	}
	return nil
}

// sign 產生給 node 的簽章，與 workceptor 的 createSignature（沒有匯出）相同。
func (n *Node) sign(node string) (string, error) {
	key, err := certificates.LoadPrivateKey(n.w.SigningKey, &certificates.OsWrapper{})
	if err != nil {
		return "", fmt.Errorf("load signing key: %w", err)
	}
	return jwt.NewWithClaims(jwt.SigningMethodRS512, &jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(n.w.SigningExpiration)),
		Audience:  jwt.ClaimStrings{node},
	}).SignedString(key)
}
