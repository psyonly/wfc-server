package gamestats

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"wwfc/gamestats/gts"
)

// capturedData 是真实主机抓包：Diamond/Pearl 启动 GTS 时 info.asp 的第二次请求
// （日志里 pid=1000110374，data=Sjsta-jcLgs=）。
const capturedData = "Sjsta-jcLgs="

const capturedPID = "1000110374"

// TestHandleWebRequestEndToEnd 走 web.go 的 HandleWebRequest，验证 /pokemondpds/
// 的请求被转交给 gts 包，并且响应是裸二进制（没有 13 字节 DWC padding、没有 sha1 尾巴）。
//
// 这个测试必须放在 gamestats 包里：gamestats 已经 import 了 gts，
// 写在 gts 包里再调用 HandleWebRequest 会构成循环引用。
func TestHandleWebRequestEndToEnd(t *testing.T) {
	// HandleWebRequest 会通过 common.GetGameInfoByName 读 game_list.tsv，
	// 这个文件按相对路径打开，测试进程的工作目录是包目录，所以要回到仓库根目录。
	if err := os.Chdir(".."); err != nil {
		t.Skipf("无法切换到仓库根目录: %v", err)
	}

	if !gameListHasPokemon(t) {
		t.Skip("game_list.tsv 里还没有 pokemondpds 条目，先加上再跑这个测试")
	}

	handler := http.HandlerFunc(HandleWebRequest)
	const host = "gamestats2.gs.nintendowifi.net"
	base := "http://" + host + "/pokemondpds/worldexchange/info.asp?pid=" + capturedPID

	// ① 第一次请求不带 hash，取挑战 token
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, base, nil))

	if first.Code != http.StatusOK {
		t.Fatalf("token 请求状态码 = %d, 期望 200", first.Code)
	}
	token := first.Body.String()
	if len(token) != 32 {
		t.Fatalf("token 长度 = %d (%q), 期望 32", len(token), token)
	}

	// ② 第二次请求带上 hash 与真机抓包的 data
	hasher := sha1.New()
	hasher.Write([]byte(gts.Gen4GTS.Salt))
	hasher.Write([]byte(token))
	hash := hex.EncodeToString(hasher.Sum(nil))

	second := httptest.NewRecorder()
	handler.ServeHTTP(second, httptest.NewRequest(http.MethodGet, base+"&hash="+hash+"&data="+capturedData, nil))

	if second.Code != http.StatusOK {
		t.Fatalf("info.asp 状态码 = %d, 期望 200", second.Code)
	}
	body := second.Body.Bytes()
	if len(body) != 2 || body[0] != 0x01 || body[1] != 0x00 {
		t.Fatalf("info.asp 响应 = % x, 期望 01 00", body)
	}
	if got := second.Header().Get("Content-Length"); got != "2" {
		t.Errorf("Content-Length = %s, 期望 2（响应体不能带任何填充）", got)
	}
}

func gameListHasPokemon(t *testing.T) bool {
	t.Helper()

	data, err := os.ReadFile("game_list.tsv")
	if err != nil {
		t.Skipf("读不到 game_list.tsv: %v", err)
	}
	return bytes.Contains(data, []byte("\t"+gts.PokemonGameStatsName+"\t"))
}
