package gts

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

// 这个测试把一次完整的交换流程走一遍（直接调处理器，不走 HTTP）：
// A 寄放 X → B 寄放 Y → B 搜索到 X → B 换走 X → A 上线领走 X。
// 覆盖 post / post_finish / search / exchange / exchange_finish / result / delete。

const (
	playerA = int32(111111)
	playerB = int32(222222)
	playerC = int32(333333)
)

// resetGtsState 清空包级的存储（中间态现在也归存储自己管）。
func resetGtsState() {
	GtsStoreDefault = newMemoryGtsStore()
}

func makeRecord(pid int32, species uint16, wants uint16) []byte {
	record := &GtsRecord{
		Species:           species,
		Gender:            GenderMale,
		Level:             50,
		RequestedSpecies:  wants,
		RequestedGender:   GenderEither,
		RequestedMinLevel: 1,
		RequestedMaxLevel: 100,
		PID:               pid,
		TrainerOT:         1234,
		TrainerCountry:    49,
		TrainerVersion:    10,
		TrainerLanguage:   2,
	}
	for i := range record.PokemonData {
		record.PokemonData[i] = byte(i)
	}
	return record.Encode()
}

// deposit 走 post.asp + post_finish.asp。
func deposit(t *testing.T, pid int32, record []byte) {
	t.Helper()

	body, _, handled := handlePokemonRequest("/worldexchange/post.asp", pid, record, "test")
	if !handled || len(body) != 2 || body[0] != 0x01 {
		t.Fatalf("post.asp(pid=%d) 响应 = % x", pid, body)
	}

	body, _, handled = handlePokemonRequest("/worldexchange/post_finish.asp", pid, make([]byte, 8), "test")
	if !handled || len(body) != 2 || body[0] != 0x01 {
		t.Fatalf("post_finish.asp(pid=%d) 响应 = % x", pid, body)
	}
}

func TestFullTradeFlow(t *testing.T) {
	// 各种族号和服务端状态都是包级共享的，这里先清干净
	resetGtsState()

	const (
		speciesX = 25  // A 寄放的
		speciesY = 133 // B 寄放的，也正是 A 想要的
	)

	// A 寄放 X（想要 Y），B 寄放 Y（想要 X）
	deposit(t, playerA, makeRecord(playerA, speciesX, speciesY))
	deposit(t, playerB, makeRecord(playerB, speciesY, speciesX))

	// info.asp：服务在线
	body, _, _ := handlePokemonRequest("/worldexchange/info.asp", playerA, nil, "test")
	if string(body) != "\x01\x00" {
		t.Fatalf("info.asp 响应 = % x", body)
	}

	// A 进 GTS，result.asp 应告诉他"你的宝可梦还在系统里"
	body, _, _ = handlePokemonRequest("/worldexchange/result.asp", playerA, nil, "test")
	if len(body) != 2 || body[0] != 0x04 {
		t.Fatalf("result.asp(未交换) 响应 = % x, 期望 04 00", body)
	}

	// B 搜索 speciesX：请求 = 种族(2) + 性别 + 最小等级 + 最大等级 + 未知 + 数量
	search := []byte{byte(speciesX), byte(speciesX >> 8), GenderEither, 1, 100, 0, 1}
	body, _, _ = handlePokemonRequest("/worldexchange/search.asp", playerB, search, "test")
	if len(body) != GtsRecordSize {
		t.Fatalf("search.asp 返回 %d 字节, 期望 %d", len(body), GtsRecordSize)
	}

	found, err := DecodeGtsRecord(body)
	if err != nil {
		t.Fatalf("搜索结果的记录解不开: %v", err)
	}
	if found.Species != speciesX {
		t.Fatalf("搜索到的种族 = %d, 期望 %d", found.Species, speciesX)
	}
	// 客户端就是靠记录里的 PID 决定 exchange.asp 要带哪个 pid
	if found.PID != playerA {
		t.Fatalf("搜索到的记录 PID = %d, 期望 %d", found.PID, playerA)
	}

	// B 发起交换：自己的记录 + 对手 pid
	exchangeData := append(makeRecord(playerB, speciesY, speciesX), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(exchangeData[GtsRecordSize:], uint32(playerA))

	body, _, _ = handlePokemonRequest("/worldexchange/exchange.asp", playerB, exchangeData, "test")
	if len(body) != GtsRecordSize {
		t.Fatalf("exchange.asp 返回 %d 字节, 期望 %d（% x）", len(body), GtsRecordSize, body)
	}
	traded, err := DecodeGtsRecord(body)
	if err != nil {
		t.Fatalf("交换响应的记录解不开: %v", err)
	}
	// 响应里应当是"换到手的那只"，也就是 A 寄放的 X
	if traded.Species != speciesX {
		t.Fatalf("换到的种族 = %d, 期望 %d", traded.Species, speciesX)
	}
	if traded.PID != playerA {
		t.Fatalf("换到的记录 PID = %d, 期望 %d", traded.PID, playerA)
	}

	// B 存档完成
	body, _, _ = handlePokemonRequest("/worldexchange/exchange_finish.asp", playerB, make([]byte, 8), "test")
	if len(body) != 2 || body[0] != 0x01 {
		t.Fatalf("exchange_finish.asp 响应 = % x, 期望 01 00", body)
	}

	// 发起者 B 的名下清空：他的宝可梦已经交出去，换到手的那只本地已经存好
	body, _, _ = handlePokemonRequest("/worldexchange/result.asp", playerB, nil, "test")
	if len(body) != 2 || body[0] != 0x05 {
		t.Fatalf("交换后 result.asp(playerB) = % x, 期望 05 00", body)
	}

	// 对手 A 名下换成 B 寄放的那只，标记为"到达"，等 A 上线领走
	body, _, _ = handlePokemonRequest("/worldexchange/result.asp", playerA, nil, "test")
	if len(body) != GtsRecordSize {
		t.Fatalf("result.asp(playerA) 返回 %d 字节, 期望 %d", len(body), GtsRecordSize)
	}
	arrived, err := DecodeGtsRecord(body)
	if err != nil {
		t.Fatalf("到达记录解不开: %v", err)
	}
	if arrived.IsExchanged != 1 {
		t.Errorf("到达记录的 IsExchanged = %d, 期望 1", arrived.IsExchanged)
	}
	if arrived.Species != speciesY {
		t.Errorf("到达的种族 = %d, 期望 %d", arrived.Species, speciesY)
	}
	if arrived.PID != playerA {
		t.Errorf("到达记录的 PID = %d, 期望 %d", arrived.PID, playerA)
	}

	// A 收下之后删除
	body, _, _ = handlePokemonRequest("/worldexchange/delete.asp", playerA, nil, "test")
	if len(body) != 2 || body[0] != 0x01 {
		t.Fatalf("delete.asp 响应 = % x, 期望 01 00", body)
	}

	// 收干净了
	body, _, _ = handlePokemonRequest("/worldexchange/result.asp", playerA, nil, "test")
	if len(body) != 2 || body[0] != 0x05 {
		t.Fatalf("delete 之后 result.asp(playerA) = % x, 期望 05 00", body)
	}
}

func TestBattletowerIsExplicitlyNotImplemented(t *testing.T) {
	_, status, handled := handlePokemonRequest("/battletower/info.asp", playerA, nil, "test")
	if !handled || status != 404 {
		t.Errorf("对战塔目前应当明确返回 404, 实际 handled=%v status=%d", handled, status)
	}
}

// 回归测试：协议里的性别是 1=雄、2=雌、3=不限，不是 PKM 的 0/1/2。
// 之前把 0 当成"不限"、把 3 当成"要一只 gender 为 3 的"，于是玩家在搜索
// 界面选"不限"时永远搜不到任何东西。
func TestSearchGenderSemantics(t *testing.T) {
	resetGtsState()

	const speciesMale = 25
	deposit(t, playerA, makeRecord(playerA, speciesMale, 133))

	cases := []struct {
		name   string
		gender uint8
		want   int
	}{
		{"不限(3)", GenderEither, 1},
		{"雄(1)", GenderMale, 1},
		{"雌(2)", GenderFemale, 0},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			search := []byte{byte(speciesMale), 0, c.gender, 1, 100, 0, 7}
			body, _, _ := handlePokemonRequest("/worldexchange/search.asp", playerB, search, "test")
			if got := len(body) / GtsRecordSize; got != c.want {
				t.Errorf("搜索性别=%s 得到 %d 条, 期望 %d 条", c.name, got, c.want)
			}
		})
	}
}

// 两台机器用同一份存档（或者同一张卡带复制出来的存档）时 pid 是一样的，
// 这种情况下自己搜不到自己寄放的记录，是协议里 WHERE pid != @pid 的必然结果。
func TestSearchExcludesOwnPid(t *testing.T) {
	resetGtsState()

	deposit(t, playerA, makeRecord(playerA, 25, 133))

	search := []byte{25, 0, GenderEither, 1, 100, 0, 7}
	body, _, _ := handlePokemonRequest("/worldexchange/search.asp", playerA, search, "test")
	if len(body) != 0 {
		t.Errorf("同一个 pid 搜索自己的记录应当返回空, 实际 %d 字节", len(body))
	}
}

func TestSearchLevelAndCountryFilter(t *testing.T) {
	resetGtsState()

	// makeRecord 造出来的是 50 级、国家 49
	deposit(t, playerA, makeRecord(playerA, 25, 133))

	cases := []struct {
		name     string
		minLevel uint8
		maxLevel uint8
		country  uint8
		want     int
	}{
		{"等级不限", 0, 0, 0, 1},
		{"1-100", 1, 100, 0, 1},
		{"1-40", 1, 40, 0, 0},
		{"51-100", 51, 100, 0, 0},
		{"国家 49", 1, 100, 49, 1},
		{"国家 1", 1, 100, 1, 0},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			search := []byte{25, 0, GenderEither, c.minLevel, c.maxLevel, 0, 7, c.country}
			body, _, _ := handlePokemonRequest("/worldexchange/search.asp", playerB, search, "test")
			if got := len(body) / GtsRecordSize; got != c.want {
				t.Errorf("%s 得到 %d 条, 期望 %d 条", c.name, got, c.want)
			}
		})
	}
}

func TestUnknownPathIsNotHandled(t *testing.T) {
	_, _, handled := handlePokemonRequest("/web/enc/lobby/checkProfile.asp", playerA, nil, "test")
	if handled {
		t.Error("Wi-Fi Plaza 的路径不应该被本模块认领")
	}
}

// 断电窗口：post.asp 之后、post_finish.asp 之前进程退出。
// 游戏那边已经存档（宝可梦从存档里删掉了），重启后必须把这条中间态前滚，
// 否则玩家凭空少一只。
func TestRecoverPendingDeposit(t *testing.T) {
	resetGtsState()

	record, err := DecodeGtsRecord(makeRecord(playerA, 25, 133))
	if err != nil {
		t.Fatalf("造出来的记录解不开: %v", err)
	}
	record.PID = playerA
	record.TimeDeposited = TimeToGtsTimestamp(time.Now().UTC())

	err = GtsStoreDefault.PutPending(&GtsPendingOp{
		PID:       playerA,
		Kind:      GtsPendingPost,
		Record:    record,
		CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("写中间态失败: %v", err)
	}

	RecoverPendingTrades()

	// 记录应当已经入库，result.asp 回 0x04（你的宝可梦还在）
	body, _, _ := handlePokemonRequest("/worldexchange/result.asp", playerA, nil, "test")
	if len(body) != 2 || body[0] != 0x04 {
		t.Fatalf("前滚后 result.asp = % x, 期望 04 00", body)
	}

	// 中间态应当被清掉，不能下次启动再滚一遍
	ops, err := GtsStoreDefault.ListPending()
	if err != nil {
		t.Fatalf("列中间态失败: %v", err)
	}
	if len(ops) != 0 {
		t.Errorf("前滚之后还剩 %d 条中间态, 期望 0 条", len(ops))
	}
}

// 断电窗口：exchange.asp 之后、exchange_finish.asp 之前进程退出。
// 玩家本地已经存好了换来的宝可梦，服务端必须把这次交换补完，
// 否则对手那只还挂在架上，同一只宝可梦会被换两次。
func TestRecoverPendingTrade(t *testing.T) {
	resetGtsState()

	const (
		speciesX = 25
		speciesY = 133
	)

	deposit(t, playerA, makeRecord(playerA, speciesX, speciesY))
	deposit(t, playerB, makeRecord(playerB, speciesY, speciesX))

	// 手动构造 exchange.asp 已经跑过、finish 还没到的状态
	upload := mustDecode(t, makeRecord(playerB, speciesY, speciesX))
	upload.PID = playerB
	upload.TimeDeposited = TimeToGtsTimestamp(time.Now().UTC())

	if _, err := GtsStoreDefault.Lock(playerA, playerB); err != nil {
		t.Fatalf("占位失败: %v", err)
	}
	err := GtsStoreDefault.PutPending(&GtsPendingOp{
		PID:       playerB,
		Kind:      GtsPendingExchange,
		Record:    upload,
		TargetPID: playerA,
		CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("写中间态失败: %v", err)
	}

	RecoverPendingTrades()

	// 发起者 B 名下清空
	body, _, _ := handlePokemonRequest("/worldexchange/result.asp", playerB, nil, "test")
	if len(body) != 2 || body[0] != 0x05 {
		t.Fatalf("前滚后 result.asp(playerB) = % x, 期望 05 00", body)
	}

	// 对手 A 名下换成 B 上传的那只，标记为待领取
	body, _, _ = handlePokemonRequest("/worldexchange/result.asp", playerA, nil, "test")
	if len(body) != GtsRecordSize {
		t.Fatalf("前滚后 result.asp(playerA) 返回 %d 字节, 期望 %d", len(body), GtsRecordSize)
	}
	arrived, err := DecodeGtsRecord(body)
	if err != nil {
		t.Fatalf("到达记录解不开: %v", err)
	}
	if arrived.IsExchanged != 1 || arrived.Species != speciesY {
		t.Errorf("到达记录 = exchanged %d, species %d; 期望 1 和 %d", arrived.IsExchanged, arrived.Species, speciesY)
	}

	// A 那只 X 不能再被搜到：它已经被换走了
	search := []byte{byte(speciesX), 0, GenderEither, 1, 100, 0, 7}
	body, _, _ = handlePokemonRequest("/worldexchange/search.asp", playerB, search, "test")
	if len(body) != 0 {
		t.Errorf("交换前滚之后 X 仍在架上, 搜索结果 %d 字节", len(body))
	}
}

// 交换是守恒操作：对手那行没了的时候，发起者的记录必须原封不动。
// 这一条是给"分步写"留的回归网——旧实现先删发起者、再发现目标不在了，
// 结果是玩家白丢一只，而客户端已经收到 0x02。
func TestCommitTradeIsAtomicWhenTargetVanishes(t *testing.T) {
	resetGtsState()

	const (
		speciesX = 25
		speciesY = 133
	)

	deposit(t, playerA, makeRecord(playerA, speciesX, speciesY))
	deposit(t, playerB, makeRecord(playerB, speciesY, speciesX))

	// B 先搜一次（exchange.asp 会校验玩家看到的是不是过期列表）
	search := []byte{byte(speciesX), byte(speciesX >> 8), GenderEither, 1, 100, 0, 1}
	if body, _, _ := handlePokemonRequest("/worldexchange/search.asp", playerB, search, "test"); len(body) != GtsRecordSize {
		t.Fatalf("search.asp 返回 %d 字节, 期望 %d", len(body), GtsRecordSize)
	}

	// B 选中 A 那只，握手期占位 + 写中间态
	exchangeData := append(makeRecord(playerB, speciesY, speciesX), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(exchangeData[GtsRecordSize:], uint32(playerA))
	body, _, _ := handlePokemonRequest("/worldexchange/exchange.asp", playerB, exchangeData, "test")
	if len(body) != GtsRecordSize {
		t.Fatalf("exchange.asp 返回 %d 字节, 期望 %d", len(body), GtsRecordSize)
	}

	// 结算之前对手那行不见了（另一个客户端取回了 / 行被清理了）
	if _, err := GtsStoreDefault.Delete(playerA); err != nil {
		t.Fatalf("删除目标记录失败: %v", err)
	}

	body, _, _ = handlePokemonRequest("/worldexchange/exchange_finish.asp", playerB, make([]byte, 8), "test")
	if len(body) != 2 || body[0] != 0x02 {
		t.Fatalf("exchange_finish.asp 响应 = % x, 期望 02 00", body)
	}

	// 关键断言：B 的宝可梦还在系统里，没被"半笔交换"吃掉
	body, _, _ = handlePokemonRequest("/worldexchange/result.asp", playerB, nil, "test")
	if len(body) != 2 || body[0] != 0x04 {
		t.Fatalf("失败结算后 result.asp(playerB) = % x, 期望 04 00（记录必须还在）", body)
	}

	// A 那边也没有被写入任何东西
	body, _, _ = handlePokemonRequest("/worldexchange/result.asp", playerA, nil, "test")
	if len(body) != 2 || body[0] != 0x05 {
		t.Fatalf("失败结算后 result.asp(playerA) = % x, 期望 05 00", body)
	}
}

// 交换成功后必须留一条流水：事后纠纷只能靠它还原"当时到底换了什么"。
func TestTradeLogIsAppended(t *testing.T) {
	resetGtsState()

	const (
		speciesX = 25
		speciesY = 133
	)

	deposit(t, playerA, makeRecord(playerA, speciesX, speciesY))
	deposit(t, playerB, makeRecord(playerB, speciesY, speciesX))

	search := []byte{byte(speciesX), byte(speciesX >> 8), GenderEither, 1, 100, 0, 1}
	handlePokemonRequest("/worldexchange/search.asp", playerB, search, "test")

	exchangeData := append(makeRecord(playerB, speciesY, speciesX), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(exchangeData[GtsRecordSize:], uint32(playerA))
	if body, _, _ := handlePokemonRequest("/worldexchange/exchange.asp", playerB, exchangeData, "test"); len(body) != GtsRecordSize {
		t.Fatalf("exchange.asp 返回 %d 字节, 期望 %d", len(body), GtsRecordSize)
	}
	if body, _, _ := handlePokemonRequest("/worldexchange/exchange_finish.asp", playerB, make([]byte, 8), "test"); len(body) != 2 || body[0] != 0x01 {
		t.Fatalf("exchange_finish.asp 响应 = % x, 期望 01 00", body)
	}

	store := GtsStoreDefault.(*memoryGtsStore)
	trades := store.Trades()
	if len(trades) != 1 {
		t.Fatalf("流水条数 = %d, 期望 1", len(trades))
	}

	entry := trades[0]
	if entry.InitiatorPID != playerB || entry.TargetPID != playerA {
		t.Errorf("流水方向 = %d -> %d, 期望 %d -> %d", entry.InitiatorPID, entry.TargetPID, playerB, playerA)
	}
	// 流水记的是"交出去的那只"，也就是 A 收到的那只 Y
	if entry.Species != speciesY {
		t.Errorf("流水里的种族 = %d, 期望 %d（交给对手的那只）", entry.Species, speciesY)
	}
	if entry.Incoming == nil || entry.Incoming.IsExchanged != 1 {
		t.Errorf("流水里的记录应当是待领取状态")
	}
}

// 玩家中途放弃交换时，占位必须能被兜底收回，否则那只宝可梦谁都碰不了。
func TestReleaseStaleLocksFreesRecord(t *testing.T) {
	resetGtsState()

	const speciesX = 25

	deposit(t, playerA, makeRecord(playerA, speciesX, 133))

	search := []byte{byte(speciesX), byte(speciesX >> 8), GenderEither, 1, 100, 0, 1}
	handlePokemonRequest("/worldexchange/search.asp", playerB, search, "test")

	exchangeData := append(makeRecord(playerB, 133, speciesX), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(exchangeData[GtsRecordSize:], uint32(playerA))
	if body, _, _ := handlePokemonRequest("/worldexchange/exchange.asp", playerB, exchangeData, "test"); len(body) != GtsRecordSize {
		t.Fatalf("exchange.asp 返回 %d 字节, 期望 %d", len(body), GtsRecordSize)
	}

	// 被 B 占着的期间，A 取不回来
	if body, _, _ := handlePokemonRequest("/worldexchange/return.asp", playerA, nil, "test"); len(body) != 2 || body[0] != 0x02 {
		t.Fatalf("占位期间 return.asp = % x, 期望 02 00", body)
	}

	// 刚占上的锁不该被回收
	if released, err := GtsStoreDefault.ReleaseStaleLocks(ReservationTTL); err != nil || released != 0 {
		t.Fatalf("回收刚建立的占位 = %d, %v; 期望 0, nil", released, err)
	}

	// 把占位时间拨到 10 分钟前，模拟玩家点了交换就退出去了
	store := GtsStoreDefault.(*memoryGtsStore)
	store.mutex.Lock()
	store.locks[playerA] = gtsLock{byPID: playerB, at: time.Now().Add(-10 * time.Minute)}
	store.mutex.Unlock()

	released, err := GtsStoreDefault.ReleaseStaleLocks(ReservationTTL)
	if err != nil {
		t.Fatalf("回收失败: %v", err)
	}
	if released != 1 {
		t.Fatalf("回收条数 = %d, 期望 1", released)
	}

	// 占位没了，A 能正常取回
	if body, _, _ := handlePokemonRequest("/worldexchange/return.asp", playerA, nil, "test"); len(body) != 2 || body[0] != 0x01 {
		t.Fatalf("回收之后 return.asp = % x, 期望 01 00", body)
	}
}

func mustDecode(t *testing.T, data []byte) *GtsRecord {
	t.Helper()

	record, err := DecodeGtsRecord(data)
	if err != nil {
		t.Fatalf("记录解不开: %v", err)
	}
	return record
}

// Explain 是排查"搜不到"时打的日志，这里只验证它会给出正确的原因。
func TestExplainReportsReason(t *testing.T) {
	resetGtsState()

	deposit(t, playerA, makeRecord(playerA, 25, 133))
	store, ok := GtsStoreDefault.(gtsStoreInspector)
	if !ok {
		t.Fatal("内存存储应当实现 gtsStoreInspector")
	}

	if lines := store.Explain(playerB, 133, GenderEither, 1, 100, 0); len(lines) != 1 ||
		!strings.Contains(lines[0], "种族 25 != 搜索的 133") {
		t.Errorf("种族不符时的说明不对: %v", lines)
	}

	if lines := store.Explain(playerA, 25, GenderEither, 1, 100, 0); len(lines) != 1 ||
		!strings.Contains(lines[0], "pid 与搜索者相同") {
		t.Errorf("同 pid 时的说明不对: %v", lines)
	}

	if lines := store.Explain(playerB, 25, GenderFemale, 1, 100, 0); len(lines) != 1 ||
		!strings.Contains(lines[0], "性别 1 不匹配搜索的 2") {
		t.Errorf("性别不符时的说明不对: %v", lines)
	}
}
