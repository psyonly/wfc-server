package gts

// 第四世代宝可梦 GTS / 对战塔的 /pokemondpds/ 处理器。
//
// 这些接口都是 DS 游戏在 gamestats2 上访问的，特点是：
//   - 一对"挑战 + 应答"请求（第一次不带 hash 拿 token，第二次带 hash 与 data）；
//   - 响应必须是裸二进制，长度就是游戏要读的字节数，不能有任何填充或尾部哈希。
//
// 本文件负责把协议层面的流程跑通：每个接口都返回官方语义的响应码，
// 记录持久化与反作弊交给 GtsStore 的实现和后续 TODO。
//
// 参考: mm201/pkmn-classic-framework 的 gts/pokemondpds.ashx.cs

import (
	"encoding/binary"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"wwfc/logging"

	"github.com/logrusorgru/aurora/v3"
)

// PokemonGameStatsName 是第四世代宝可梦在 game_list.tsv 里的 game 名。
// 除它之外的 game 名不受本模块影响。
const PokemonGameStatsName = "pokemondpds"

// ---------------------------------------------------------------------------
// 存储后端
// ---------------------------------------------------------------------------

// GtsStore 是 GTS 记录的存储后端。骨架里用内存实现，接 PostgreSQL 时按同样的
// 接口实现一份替换 GtsStoreDefault 即可（建表见 database/schema.go 的 gtsSchema）。
//
// 所有方法都返回 error。这不是形式主义：存储故障和业务否定必须分开，
// 前者要让客户端重试（HTTP 5xx），后者才走 2 字节协议码（0x02/0x05/0x0E）。
// 把两者混成一个 bool，数据库抖一下就变成"你的宝可梦不存在"，
// 玩家很可能据此以为宝可梦丢了。
//
// 返回值里的 bool 一律表示业务结果，语义见各方法注释。
type GtsStore interface {
	// DataForUser 返回该 pid 名下寄放的记录，没有则返回 (nil, nil)。
	DataForUser(pid int32) (*GtsRecord, error)
	// Deposit 保存一条**新的**寄放记录（对应 INSERT ... ON CONFLICT DO NOTHING）。
	// 返回 false 表示该 pid 名下已经有记录了，调用方翻译成 0x0E。
	Deposit(record *GtsRecord) (bool, error)
	// CommitTrade 结算一笔交换：清空 initiatorPID 名下的记录，并把 incoming
	// 写到对手名下、标记为待领取。incoming.PID 必须是目标（对手）的 pid。
	//
	// 这两步是一个原子操作，存储层必须用事务（或等价的临界区）实现：
	// 分开写的话，中间断电会凭空多出或少掉一只宝可梦。
	// 返回 false 表示对手那一行已经不在、或已经被别人换走——此时什么都没改。
	CommitTrade(initiatorPID int32, incoming *GtsRecord) (bool, error)
	// Delete 删除该 pid 名下的记录。返回 false 表示本来就没有。
	Delete(pid int32) (bool, error)
	// Search 按搜索条件查出至多 count 条记录，按寄放时间倒序。
	Search(pid int32, species uint16, gender uint8, minLevel uint8, maxLevel uint8, country uint8, count int) ([]*GtsRecord, error)
	// SetLastSearch / LastSearch 记录玩家最近一次搜索的时间，
	// exchange.asp 用它判断玩家看到的是不是过期列表。
	// 这个值必须落盘：丢了之后所有交换都会被判成过期（0x02）。
	SetLastSearch(pid int32) error
	LastSearch(pid int32) (uint64, bool, error)
	// Lock 把 pid 名下的记录锁给 byPID 做交换，避免两个人同时抢同一只。
	// 返回 false 表示已经被别人锁住。
	Lock(pid int32, byPID int32) (bool, error)
	// CheckLock 判断 pid 名下的记录是否可以被 byPID 操作。
	CheckLock(pid int32, byPID int32) (bool, error)
	// Unlock 释放锁。
	Unlock(pid int32) error
	// ReleaseStaleLocks 清掉持有时间超过 maxAge 的锁，返回清掉的条数。
	// 玩家点了交换却中途退出时，那只宝可梦会被一直占着，直到这条兜底把锁收回。
	ReleaseStaleLocks(maxAge time.Duration) (int, error)

	// PutPending 保存（覆盖）一个 pid 的中间状态。
	PutPending(op *GtsPendingOp) error
	// TakePending 取走并删除中间状态；不存在时返回 (nil, nil)。
	// 是否"太旧"由调用方决定，存储层不替它丢数据。
	TakePending(pid int32) (*GtsPendingOp, error)
	// ListPending 列出全部中间状态，供启动时前滚。
	ListPending() ([]*GtsPendingOp, error)
	// DeletePending 删除中间状态。
	DeletePending(pid int32) error

	// LogTrade 记一笔成功交换的流水（只追加，不改记录本身）。
	// incoming 是交给对手的那只，PID 已经是对手的 pid。
	// 流水只用于事后追溯，失败不该影响交易结果，调用方只记日志。
	LogTrade(initiatorPID int32, incoming *GtsRecord) error
}

// ReservationTTL 是交换握手的租约时长。
//
// 语义是"过了这么久还没结算，就认为发起者已经放弃"，那只宝可梦重新可取回。
// 太短会在慢网络下误伤正常交换，太长会让放弃的宝可梦被白白占住。
const ReservationTTL = 5 * time.Minute

// GtsTradeLogEntry 是一条交换流水。内存实现留着它给测试断言，
// 线上写入 gts_trade_log 表。
type GtsTradeLogEntry struct {
	InitiatorPID     int32
	TargetPID        int32
	Species          uint16
	RequestedSpecies uint16
	Incoming         *GtsRecord
	RecordedAt       time.Time
}

// gtsLock 是内存锁，带持有时间，才能支持租约回收。
type gtsLock struct {
	byPID int32
	at    time.Time
}

// GtsStoreDefault 是默认存储后端，进程内内存实现。
// 重启会丢数据，只用于本地调试和单测；线上由 gamestats 注入 PostgreSQL 实现。
var GtsStoreDefault GtsStore = newMemoryGtsStore()

type memoryGtsStore struct {
	mutex      sync.Mutex
	records    map[int32]*GtsRecord
	lastSearch map[int32]uint64
	locks      map[int32]gtsLock
	pending    map[int32]*GtsPendingOp
	trades     []GtsTradeLogEntry
}

func newMemoryGtsStore() *memoryGtsStore {
	return &memoryGtsStore{
		records:    make(map[int32]*GtsRecord),
		lastSearch: make(map[int32]uint64),
		locks:      make(map[int32]gtsLock),
		pending:    make(map[int32]*GtsPendingOp),
	}
}

func (s *memoryGtsStore) DataForUser(pid int32) (*GtsRecord, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	record := s.records[pid]
	if record == nil {
		return nil, nil
	}
	return record.Clone(), nil
}

func (s *memoryGtsStore) Deposit(record *GtsRecord) (bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	// 对应数据库里的 UNIQUE(owner_pid)：已有记录时不覆盖，让调用方回 0x0E。
	if s.records[record.PID] != nil {
		return false, nil
	}

	s.records[record.PID] = record.Clone()
	return true, nil
}

func (s *memoryGtsStore) CommitTrade(initiatorPID int32, incoming *GtsRecord) (bool, error) {
	if incoming == nil {
		return false, fmt.Errorf("commit trade: incoming record is nil")
	}

	// 整个方法只持一次锁，等价于数据库里的事务：中间态对别的请求不可见。
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.records[incoming.PID] == nil {
		return false, nil
	}

	delete(s.records, initiatorPID)
	delete(s.locks, initiatorPID)
	s.records[incoming.PID] = incoming.Clone()
	// 对手那行已经换成待领取的记录了，占位没有意义，跟数据库版一样顺手释放。
	delete(s.locks, incoming.PID)
	return true, nil
}

func (s *memoryGtsStore) Delete(pid int32) (bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.records[pid] == nil {
		return false, nil
	}
	delete(s.records, pid)
	delete(s.locks, pid)
	return true, nil
}

func (s *memoryGtsStore) Search(pid int32, species uint16, gender uint8, minLevel uint8, maxLevel uint8, country uint8, count int) ([]*GtsRecord, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	var results []*GtsRecord
	for ownerPID, record := range s.records {
		if ownerPID == pid || record.IsExchanged != 0 {
			continue
		}
		if record.Species != species {
			continue
		}
		if !genderMatches(gender, record.Gender) {
			continue
		}
		if !CheckLevels(minLevel, maxLevel, record.Level) {
			continue
		}
		if country != 0 && record.TrainerCountry != country {
			continue
		}

		results = append(results, record.Clone())
	}

	// 参考实现是 ORDER BY TimeDeposited DESC，这里照做，保证玩家先看到最新的。
	sort.Slice(results, func(i, j int) bool {
		if results[i].TimeDeposited != results[j].TimeDeposited {
			return results[i].TimeDeposited > results[j].TimeDeposited
		}
		return results[i].PID < results[j].PID
	})

	if len(results) > count {
		results = results[:count]
	}
	return results, nil
}

// Summary 输出存储里每一条记录的一行摘要，仅供排查"搜不到"时打日志用。
func (s *memoryGtsStore) Summary() []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	lines := make([]string, 0, len(s.records))
	for pid, record := range s.records {
		lines = append(lines, fmt.Sprintf("pid=%d %s", pid, record.Describe()))
	}
	sort.Strings(lines)
	return lines
}

// Explain 逐条说明存储里的记录为什么没有被这次搜索命中，仅用于排查。
func (s *memoryGtsStore) Explain(pid int32, species uint16, gender uint8, minLevel uint8, maxLevel uint8, country uint8) []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	lines := make([]string, 0, len(s.records))
	for ownerPID, record := range s.records {
		var reasons []string

		if ownerPID == pid {
			reasons = append(reasons, "pid 与搜索者相同：自己寄放的不出现在搜索结果里")
		}
		if record.IsExchanged != 0 {
			reasons = append(reasons, "已被换走，等原主人领取")
		}
		if record.Species != species {
			reasons = append(reasons, fmt.Sprintf("种族 %d != 搜索的 %d", record.Species, species))
		}
		if !genderMatches(gender, record.Gender) {
			reasons = append(reasons, fmt.Sprintf("性别 %d 不匹配搜索的 %d", record.Gender, gender))
		}
		if !CheckLevels(minLevel, maxLevel, record.Level) {
			reasons = append(reasons, fmt.Sprintf("等级 %d 不在 %d-%d", record.Level, minLevel, maxLevel))
		}
		if country != 0 && record.TrainerCountry != country {
			reasons = append(reasons, fmt.Sprintf("国家 %d != 搜索的 %d", record.TrainerCountry, country))
		}
		if len(reasons) == 0 {
			reasons = append(reasons, "本应命中")
		}

		lines = append(lines, fmt.Sprintf("pid=%d %s <- %s", ownerPID, record.Describe(), strings.Join(reasons, "，")))
	}
	sort.Strings(lines)
	return lines
}

func (s *memoryGtsStore) SetLastSearch(pid int32) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.lastSearch[pid] = TimeToGtsTimestamp(time.Now().UTC())
	return nil
}

func (s *memoryGtsStore) LastSearch(pid int32) (uint64, bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	value, ok := s.lastSearch[pid]
	return value, ok, nil
}

func (s *memoryGtsStore) Lock(pid int32, byPID int32) (bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	lock, locked := s.locks[pid]
	// 自己重复占位算成功，但要把时间刷新一下：租约是"最后一次动作之后 5 分钟"。
	if locked && lock.byPID != byPID {
		return false, nil
	}
	s.locks[pid] = gtsLock{byPID: byPID, at: time.Now()}
	return true, nil
}

func (s *memoryGtsStore) CheckLock(pid int32, byPID int32) (bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	lock, locked := s.locks[pid]
	return !locked || lock.byPID == byPID, nil
}

func (s *memoryGtsStore) Unlock(pid int32) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	delete(s.locks, pid)
	return nil
}

func (s *memoryGtsStore) ReleaseStaleLocks(maxAge time.Duration) (int, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	// 内存实现没有 CURRENT_TIMESTAMP，用进程内时钟算；语义与 SQL 版一致。
	deadline := time.Now().Add(-maxAge)
	released := 0
	for pid, lock := range s.locks {
		if lock.at.Before(deadline) {
			delete(s.locks, pid)
			released++
		}
	}
	return released, nil
}

func clonePendingOp(op *GtsPendingOp) *GtsPendingOp {
	clone := *op
	if op.Record != nil {
		clone.Record = op.Record.Clone()
	}
	return &clone
}

func (s *memoryGtsStore) PutPending(op *GtsPendingOp) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.pending[op.PID] = clonePendingOp(op)
	return nil
}

func (s *memoryGtsStore) TakePending(pid int32) (*GtsPendingOp, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	op := s.pending[pid]
	if op == nil {
		return nil, nil
	}
	delete(s.pending, pid)
	return clonePendingOp(op), nil
}

func (s *memoryGtsStore) ListPending() ([]*GtsPendingOp, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	ops := make([]*GtsPendingOp, 0, len(s.pending))
	for _, op := range s.pending {
		ops = append(ops, clonePendingOp(op))
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].CreatedAt.Before(ops[j].CreatedAt) })
	return ops, nil
}

func (s *memoryGtsStore) DeletePending(pid int32) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	delete(s.pending, pid)
	return nil
}

func (s *memoryGtsStore) LogTrade(initiatorPID int32, incoming *GtsRecord) error {
	if incoming == nil {
		return fmt.Errorf("log trade: incoming record is nil")
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.trades = append(s.trades, GtsTradeLogEntry{
		InitiatorPID:     initiatorPID,
		TargetPID:        incoming.PID,
		Species:          incoming.Species,
		RequestedSpecies: incoming.RequestedSpecies,
		Incoming:         incoming.Clone(),
		RecordedAt:       time.Now(),
	})
	return nil
}

// Trades 返回内存里攒下的交换流水，只给测试用（不在 GtsStore 接口里）。
func (s *memoryGtsStore) Trades() []GtsTradeLogEntry {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	return append([]GtsTradeLogEntry(nil), s.trades...)
}

// ---------------------------------------------------------------------------
// 跨请求状态
// ---------------------------------------------------------------------------

// GtsPendingOp 保存 post.asp / exchange.asp 与它们的 _finish 之间的中间状态。
//
// 这一对请求之间隔着一次存档，所以状态必须放在服务端——而且必须落盘：
//   - post.asp 返回后，游戏已经把宝可梦从存档里删掉了；
//   - exchange.asp 返回后，游戏已经把对手的宝可梦写进存档了。
//
// 此时进程如果丢掉这条状态，玩家要么凭空少一只，要么凭空多一只。
// 所以它的语义不是"缓存"，而是"已经对客户端承诺、但还没结算的交易"，
// 重启后只能前滚（roll forward），不能丢弃。
type GtsPendingOp struct {
	PID       int32
	Kind      string
	Record    *GtsRecord // post.asp / exchange.asp 上传的那只
	TargetPID int32      // exchange 时想换的对手；post 时为 0
	CreatedAt time.Time
}

// 中间状态的两种类型，取值同时用作数据库里 gts_pending.kind 的取值。
const (
	GtsPendingPost     = "post"
	GtsPendingExchange = "exchange"
)

// pendingOpLateThreshold 只是"这次 _finish 来得有点晚"的日志阈值，不是丢弃条件。
// 超过它照样结算：游戏已经存档了，晚到的 finish 更应该补上。
const pendingOpLateThreshold = 5 * time.Minute

func setPendingOp(pid int32, op *GtsPendingOp) error {
	op.PID = pid
	op.CreatedAt = time.Now()
	return GtsStoreDefault.PutPending(op)
}

// takePendingOp 取走并清掉中间状态；不存在时返回 (nil, nil)。
func takePendingOp(moduleName string, pid int32, kind string) (*GtsPendingOp, error) {
	op, err := GtsStoreDefault.TakePending(pid)
	if err != nil || op == nil {
		return nil, err
	}

	if age := time.Since(op.CreatedAt); age > pendingOpLateThreshold {
		logging.Warn(moduleName, "Late", aurora.Cyan(kind), "state for pid",
			aurora.Cyan(pid), "age", aurora.Cyan(age.String()), "- committing anyway")
	}
	return op, nil
}

// commitTrade 结算一笔交换：
//   - 发起者(op.PID)名下清空：他的宝可梦已经交出去，换来的那只本地已经存好；
//   - 对手(op.TargetPID)名下换成发起者上传的那只，标记 IsExchanged，
//     等对手下次进 GTS 时由 result.asp 领走，再由 delete.asp 清除。
//
// 返回 false 表示对手那一行已经不在了：玩家本地已经拿到宝可梦，服务端却没有
// 记录对应，属于只能记日志、无法自动补救的异常路径。
//
// 这两步交给存储层原子提交（PostgreSQL 实现里是单事务），所以这里不再分步判错，
// 也不需要单独 Unlock：目标行的占位在同一个事务里一并释放。
func commitTrade(moduleName string, op *GtsPendingOp) (bool, error) {
	incoming := op.Record.Clone()
	incoming.PID = op.TargetPID
	incoming.TimeDeposited = op.Record.TimeDeposited
	incoming.TimeExchanged = TimeToGtsTimestamp(time.Now().UTC())
	incoming.IsExchanged = 0x01

	committed, err := GtsStoreDefault.CommitTrade(op.PID, incoming)
	if err != nil {
		return false, err
	}
	if !committed {
		logging.Error(moduleName, "Target record vanished during trade:",
			aurora.Cyan(op.PID), "->", aurora.Cyan(op.TargetPID))
		return false, nil
	}

	// 流水是"事后追溯"用的，不是交易的一部分：写失败不能反过来让交易失败，
	// 玩家那边宝可梦已经易手了，这时候回 5xx 只会让他重试出一个更坏的状态。
	if err := GtsStoreDefault.LogTrade(op.PID, incoming); err != nil {
		logging.Error(moduleName, "Failed to append trade log:", err.Error())
	}

	return true, nil
}

// RecoverPendingTrades 把上次进程留下的、已经对客户端承诺但还没结算的操作补完。
//
// 必须在开始处理请求之前调用。对每一条中间状态的处理策略是"一律前滚"：
// 补做它，而不是丢掉它。只有确实无法前滚（对手的记录已经不在、或者该 pid
// 名下已经有记录）时才删除并告警——那种情况下数据已经不一致，需要人工介入。
//
// 取舍说清楚：post.asp 与"游戏存档"之间的极短窗口里崩溃，前滚会让玩家
// 多出一只；而另一种选择（丢弃）在存档之后崩溃就会让玩家少一只。丢档比复制
// 难补救得多，所以这里选前滚。交换那边同理，且窗口更窄。
func RecoverPendingTrades() {
	ops, err := GtsStoreDefault.ListPending()
	if err != nil {
		logging.Error("GTS", "Failed to list pending operations:", err.Error())
		return
	}
	if len(ops) == 0 {
		return
	}

	logging.Notice("GTS", "Rolling forward", aurora.Cyan(len(ops)), "pending operation(s) from the previous run")
	for _, op := range ops {
		recoverPendingOp(op)
	}
}

func recoverPendingOp(op *GtsPendingOp) {
	if op == nil || op.Record == nil {
		return
	}

	age := time.Since(op.CreatedAt).Round(time.Second)

	switch op.Kind {
	case GtsPendingPost:
		deposited, err := GtsStoreDefault.Deposit(op.Record)
		if err != nil {
			// 留着重试：下次启动还会看到这一条，数据不会丢。
			logging.Error("GTS", "Failed to roll forward deposit for pid", aurora.Cyan(op.PID), ":", err.Error())
			return
		}
		if deposited {
			logging.Notice("GTS", "Rolled forward deposit for pid", aurora.Cyan(op.PID), "age", aurora.Cyan(age.String()))
		} else {
			logging.Warn("GTS", "Pending deposit for pid", aurora.Cyan(op.PID), "was already applied")
		}

	case GtsPendingExchange:
		committed, err := commitTrade("GTS", op)
		if err != nil {
			logging.Error("GTS", "Failed to roll forward trade for pid", aurora.Cyan(op.PID), ":", err.Error())
			return
		}
		if committed {
			logging.Notice("GTS", "Rolled forward trade", aurora.Cyan(op.PID), "->", aurora.Cyan(op.TargetPID), "age", aurora.Cyan(age.String()))
		}

	default:
		logging.Error("GTS", "Unknown pending kind:", aurora.Cyan(op.Kind), "for pid", aurora.Cyan(op.PID))
	}

	// 成功结算，或者已经确定无法再前滚，都要把这一条清掉。
	if err := GtsStoreDefault.DeletePending(op.PID); err != nil {
		logging.Error("GTS", "Failed to clear pending operation for pid", aurora.Cyan(op.PID), ":", err.Error())
	}
}

// ---------------------------------------------------------------------------
// 入口
// ---------------------------------------------------------------------------

// shortResponse 生成 2 字节小端响应码，例如 0x0005 -> "05 00"。
func shortResponse(value uint16) []byte {
	return []byte{byte(value), byte(value >> 8)}
}

// storeError 把存储层故障翻译成 HTTP 500。
//
// 这一层映射是整个落库改造里最容易写错的地方：此时响应还没写出去，
// 必须让客户端重试；一旦退化成 0x02/0x03/0x05 这类业务否定码，
// 就等于告诉玩家"你的宝可梦不在系统里"，而它其实只是数据库抖了一下。
func storeError(moduleName string, op string, err error) ([]byte, int, bool) {
	logging.Error(moduleName, "GTS store failed in", aurora.Cyan(op), ":", err.Error())
	return nil, http.StatusInternalServerError, true
}

// gtsStoreInspector 是存储后端的可选接口。内存实现提供可读摘要与"为什么没命中"
// 的说明，供搜索结果为 0 时打日志用；换成数据库实现时可以不实现它。
type gtsStoreInspector interface {
	Summary() []string
	Explain(pid int32, species uint16, gender uint8, minLevel uint8, maxLevel uint8, country uint8) []string
}

// logGtsStoreContents 把存储里的记录逐条打出来，并说明这次搜索为什么没命中，
// 方便一眼判断问题出在寄放（压根没入库）还是筛选条件。
func logGtsStoreContents(moduleName string, pid int32, species uint16, gender uint8, minLevel uint8, maxLevel uint8, country uint8) {
	inspector, ok := GtsStoreDefault.(gtsStoreInspector)
	if !ok {
		return
	}

	if len(inspector.Summary()) == 0 {
		logging.Warn(moduleName, "GTS store is empty — nothing was ever deposited (check post_finish.asp)")
		return
	}

	for _, line := range inspector.Explain(pid, species, gender, minLevel, maxLevel, country) {
		logging.Info(moduleName, "  ", line)
	}
}

// IsPokemonGameStatsPath 判断这次 gamestats 请求是不是第四世代宝可梦的。
// web.go 用它决定要不要把请求交给本模块（从而跳过 DWC padding 与尾部哈希）。
func IsPokemonGameStatsPath(gameName string) bool {
	return gameName == PokemonGameStatsName
}

// HTTPError 表示"响应还没有写出去，调用方需要自己回一个错误页"。
// 用它而不是裸的 (status, msg) 是为了让"已经写好二进制响应"和"需要写错误页"
// 在类型上互斥——避免成功响应写完之后又被追加一个错误页。
type HTTPError struct {
	Status int
	Text   string
}

func (e *HTTPError) Error() string { return e.Text }

// HandlePokemonGameStats 处理一次"带 hash"的宝可梦 gamestats 请求。
// 成功时直接写出裸二进制响应并返回 nil；失败时什么都不写，返回 *HTTPError
// 交给调用方（web.go）统一回错误页。
//
// 响应必须是裸二进制：只有 Content-Length 一个头有意义，DS 不看别的头，
// 也不能有 DWC padding 或尾部哈希。
func HandlePokemonGameStats(w http.ResponseWriter, subPath string, query url.Values, token string, moduleName string) *HTTPError {
	pidValue, err := strconv.ParseInt(query.Get("pid"), 10, 32)
	if err != nil {
		logging.Warn(moduleName, "Missing or invalid pid:", aurora.Cyan(query.Get("pid")))
		return &HTTPError{http.StatusBadRequest, "400 Bad Request"}
	}
	pid := int32(pidValue)

	if !Gen4GTS.VerifyHash(query.Get("hash"), token) {
		// 正常流程下 hash 一定对得上（token 是由同一个 pid 的第一次请求换来的），
		// 对不上说明不是我们发出去的挑战值，直接拒掉。
		logging.Warn(moduleName, "Invalid gamestats hash")
		return &HTTPError{http.StatusBadRequest, "400 Bad Request"}
	}

	payloadPID, payload, err := Gen4GTS.DecodeRequest(query.Get("data"))
	if err != nil {
		logging.Warn(moduleName, "Failed to decode gamestats request:", err.Error())
		return &HTTPError{http.StatusBadRequest, "400 Bad Request"}
	}

	if payloadPID != pid {
		logging.Warn(moduleName, "Pid in payload does not match query:", aurora.Cyan(payloadPID), "!=", aurora.Cyan(pid))
		return &HTTPError{http.StatusBadRequest, "400 Bad Request"}
	}

	response, status, handled := handlePokemonRequest(subPath, pid, payload, moduleName)
	if !handled {
		logging.Warn(moduleName, "Unhandled path:", aurora.Cyan(subPath))
		return &HTTPError{http.StatusNotFound, "404 Not Found"}
	}

	if status != 0 {
		return &HTTPError{status, fmt.Sprintf("%d %s", status, http.StatusText(status))}
	}

	writeBinaryResponse(w, response)

	return nil
}

// writeBinaryResponse 写一个不带任何填充的二进制响应。
func writeBinaryResponse(w http.ResponseWriter, response []byte) {
	w.Header().Set("Content-type", "application/octet-stream")
	w.Header().Set("Server", "Microsoft-IIS/6.0")
	w.Header().Add("Server", "GSTPRDSTATSWEB2")
	w.Header().Set("X-Powered-By", "ASP.NET")
	w.Header().Set("Content-Length", strconv.Itoa(len(response)))
	w.WriteHeader(http.StatusOK)

	if _, err := w.Write(response); err != nil {
		logging.Error("GSTATS", "Error writing response:", err)
	}
}

// handlePokemonRequest 处理 /pokemondpds/ 下的请求。
// path 是去掉域名后的路径（可以带也可以不带 /pokemondpds 前缀），
// data 是解密后的请求负载（不含校验和与 pid）。
//
// 返回 (响应体, HTTP 状态码, 是否已处理)；状态码为 0 表示 200。
// 返回的响应体已经是严格按协议拼好的裸二进制，调用方不要再做任何加工。
func handlePokemonRequest(path string, pid int32, data []byte, moduleName string) ([]byte, int, bool) {
	if strings.HasPrefix(path, "/pokemondpds") {
		path = strings.TrimPrefix(path, "/pokemondpds")
	}

	switch path {
	// 启动时上报训练家资料。D/P 不调用它，Pt/HG/SS 在 info.asp 之后必调。
	// 官方对 GTS 场景的应答是 8 个 0。
	case "/common/setProfile.asp":
		if len(data) != 100 {
			logging.Warn(moduleName, "setProfile.asp: unexpected payload length", aurora.Cyan(len(data)))
			return nil, http.StatusBadRequest, true
		}

		// TODO: 解析 TrainerProfile4 并入库（昵称、国家、Wii 邮件地址等）
		return make([]byte, 8), 0, true

	// GTS 是否在线的探测。0x0001 表示一切正常。
	case "/worldexchange/info.asp":
		if len(data) != 0 {
			logging.Warn(moduleName, "info.asp: unexpected payload length", aurora.Cyan(len(data)))
		}
		return shortResponse(1), 0, true

	// 启动时以及查看自己寄放的宝可梦状态时调用。
	case "/worldexchange/result.asp":
		record, err := GtsStoreDefault.DataForUser(pid)
		if err != nil {
			return storeError(moduleName, "result.asp", err)
		}
		switch {
		case record == nil:
			return shortResponse(5), 0, true // 系统里没有你的宝可梦
		case record.IsExchanged != 0:
			return record.Encode(), 0, true // 有人换给了你，把这只递过去
		default:
			return shortResponse(4), 0, true // 你的宝可梦还在，还没被换走
		}

	// 查看寄放详情 / 取回前的确认。
	case "/worldexchange/get.asp":
		record, err := GtsStoreDefault.DataForUser(pid)
		if err != nil {
			return storeError(moduleName, "get.asp", err)
		}
		if record == nil {
			return shortResponse(5), 0, true
		}
		return record.Encode(), 0, true

	// 收到别人换给你的宝可梦之后，把它从系统里删掉。
	case "/worldexchange/delete.asp":
		record, err := GtsStoreDefault.DataForUser(pid)
		if err != nil {
			return storeError(moduleName, "delete.asp", err)
		}
		if record == nil {
			return shortResponse(3), 0, true
		}
		if record.IsExchanged == 0 {
			// 系统里是你自己寄放的那只，应该走 return.asp
			return shortResponse(3), 0, true
		}
		deleted, err := GtsStoreDefault.Delete(pid)
		if err != nil {
			return storeError(moduleName, "delete.asp", err)
		}
		if !deleted {
			return shortResponse(5), 0, true
		}
		// 流水不在这里记：交换在 commitTrade 那一刻就已经成立并入库了，
		// 而到这一步传入的记录只剩"谁收到"，发起者是谁已经丢失（PID 被改成
		// 领取者的了）。所以 gts_trade_log 由 commitTrade 写，这里只负责清场。
		return shortResponse(1), 0, true

	// 取回自己寄放、还没被换走的宝可梦。
	case "/worldexchange/return.asp":
		record, err := GtsStoreDefault.DataForUser(pid)
		if err != nil {
			return storeError(moduleName, "return.asp", err)
		}
		if record == nil || record.IsExchanged != 0 {
			return shortResponse(2), 0, true
		}
		// 被别人的交换占着的时候取不回来，先查锁再删，两条语句之间不会插入
		// 真正的删除逻辑——真正的一致性由数据库实现的 DELETE ... WHERE 保证。
		lockFree, err := GtsStoreDefault.CheckLock(pid, pid)
		if err != nil {
			return storeError(moduleName, "return.asp", err)
		}
		if !lockFree {
			return shortResponse(2), 0, true
		}
		deleted, err := GtsStoreDefault.Delete(pid)
		if err != nil {
			return storeError(moduleName, "return.asp", err)
		}
		if !deleted {
			return shortResponse(2), 0, true
		}
		return shortResponse(1), 0, true

	// 寄放一只宝可梦。此时游戏还没存档，真正的入库要等 post_finish.asp。
	case "/worldexchange/post.asp":
		if len(data) != GtsRecordSize {
			logging.Warn(moduleName, "post.asp: unexpected payload length", aurora.Cyan(len(data)))
			return nil, http.StatusBadRequest, true
		}

		existing, err := GtsStoreDefault.DataForUser(pid)
		if err != nil {
			return storeError(moduleName, "post.asp", err)
		}
		if existing != nil {
			// 系统里已经有一只了，把玩家顶出去让他重新查状态
			return shortResponse(0x0E), 0, true
		}

		record, err := DecodeGtsRecord(data)
		if err != nil {
			logging.Error(moduleName, "post.asp: failed to decode record:", err.Error())
			return nil, http.StatusBadRequest, true
		}

		record.IsExchanged = 0
		logging.Info(moduleName, "GTS deposit request from", aurora.Cyan(pid), ":", record.Describe())
		if !record.Validate() {
			// 0x0C = "这只宝可梦不能拿出来交换"
			logging.Warn(moduleName, "GTS deposit rejected by validation:", record.Describe())
			return shortResponse(0x0C), 0, true
		}

		// 这两个字段游戏上传时是空的，必须由服务端填。
		record.TimeDeposited = TimeToGtsTimestamp(time.Now().UTC())
		record.TimeExchanged = 0
		record.PID = pid

		if err := setPendingOp(pid, &GtsPendingOp{Kind: GtsPendingPost, Record: record}); err != nil {
			return storeError(moduleName, "post.asp", err)
		}
		return shortResponse(1), 0, true

	// 游戏存档完成，把 post.asp 暂存的记录真正入库。
	case "/worldexchange/post_finish.asp":
		if len(data) != 8 {
			logging.Warn(moduleName, "post_finish.asp: unexpected payload length", aurora.Cyan(len(data)))
			return nil, http.StatusBadRequest, true
		}

		op, err := takePendingOp(moduleName, pid, "post_finish.asp")
		if err != nil {
			return storeError(moduleName, "post_finish.asp", err)
		}
		if op == nil || op.Record == nil {
			logging.Warn(moduleName, "post_finish.asp: no pending deposit for pid", aurora.Cyan(pid))
			return shortResponse(2), 0, true
		}

		deposited, err := GtsStoreDefault.Deposit(op.Record)
		if err != nil {
			// 取 pending 时就已经把它删掉了，这次没结算成功就放回去：
			// 否则数据库抖一下，玩家的宝可梦就跟着那条中间态一起消失。
			if restoreErr := setPendingOp(pid, op); restoreErr != nil {
				logging.Error(moduleName, "post_finish.asp: failed to restore pending state:", restoreErr.Error())
			}
			return storeError(moduleName, "post_finish.asp", err)
		}
		if !deposited {
			// 该 pid 名下已经有记录了（并发寄放 / 重启后重复提交），
			// 按"系统里已经有一只"处理，让玩家重新查状态。
			logging.Warn(moduleName, "post_finish.asp: pid already has a record", aurora.Cyan(pid))
			return shortResponse(0x0E), 0, true
		}
		logging.Info(moduleName, "GTS deposit committed:", aurora.Cyan(pid), "->", op.Record.Describe())
		return shortResponse(1), 0, true

	// 搜索别人寄放的宝可梦，响应是若干条 292 字节记录首尾相接。
	case "/worldexchange/search.asp":
		if len(data) < 7 || len(data) > 8 {
			logging.Warn(moduleName, "search.asp: unexpected payload length", aurora.Cyan(len(data)))
			return nil, http.StatusBadRequest, true
		}

		species := binary.LittleEndian.Uint16(data[0:])
		if species == 0 {
			return nil, http.StatusBadRequest, true
		}

		gender := data[2]
		minLevel := data[3]
		maxLevel := data[4]
		// data[5] 含义未知
		resultsCount := int(data[6])
		var country uint8
		if len(data) > 7 {
			country = data[7]
		}

		if resultsCount < 1 {
			// 玩家本来就没要结果，直接回空
			return nil, 0, true
		}
		if resultsCount > 7 {
			resultsCount = 7
		}

		records, err := GtsStoreDefault.Search(pid, species, gender, minLevel, maxLevel, country, resultsCount)
		if err != nil {
			return storeError(moduleName, "search.asp", err)
		}
		response := make([]byte, 0, len(records)*GtsRecordSize)
		for _, record := range records {
			response = append(response, record.Encode()...)
		}

		logging.Info(moduleName, "GTS search:",
			"species", aurora.Cyan(species),
			"gender", aurora.Cyan(gender),
			"level", aurora.Cyan(fmt.Sprintf("%d-%d", minLevel, maxLevel)),
			"country", aurora.Cyan(country),
			"want", aurora.Cyan(resultsCount),
			"->", aurora.Cyan(len(records)), "record(s)")
		if len(records) == 0 {
			// 搜不到时把存储里的东西全打出来，并说明每条为什么没命中，
			// 一眼就能看出是"没存进去"还是"被筛选条件挡掉了"。
			logGtsStoreContents(moduleName, pid, species, gender, minLevel, maxLevel, country)
		}

		if err := GtsStoreDefault.SetLastSearch(pid); err != nil {
			// 搜索结果本身没问题，但没记下这次搜索就会让紧跟着的 exchange.asp
			// 判成"过期列表"（0x02），玩家会看到"能搜到却换不了"。
			// 与其给出这个假成功，不如让客户端重试。
			return storeError(moduleName, "search.asp", err)
		}
		return response, 0, true

	// 发起交换：292 字节记录 + 末尾 4 字节"想换的对手 pid"。
	case "/worldexchange/exchange.asp":
		if len(data) != GtsRecordSize+4 {
			logging.Warn(moduleName, "exchange.asp: unexpected payload length", aurora.Cyan(len(data)))
			return nil, http.StatusBadRequest, true
		}

		upload, err := DecodeGtsRecord(data[:GtsRecordSize])
		if err != nil {
			logging.Error(moduleName, "exchange.asp: failed to decode record:", err.Error())
			return nil, http.StatusBadRequest, true
		}
		upload.IsExchanged = 0
		targetPID := int32(binary.LittleEndian.Uint32(data[GtsRecordSize:]))

		target, err := GtsStoreDefault.DataForUser(targetPID)
		if err != nil {
			return storeError(moduleName, "exchange.asp", err)
		}
		lastSearch, searched, err := GtsStoreDefault.LastSearch(pid)
		if err != nil {
			return storeError(moduleName, "exchange.asp", err)
		}

		// 玩家搜索之后目标被换走或取回 → 他看到的是过期列表
		if target == nil || !searched ||
			target.TimeDeposited > lastSearch ||
			target.IsExchanged != 0 {
			return shortResponse(2), 0, true
		}

		if !upload.Validate() || !upload.CanTrade(target) {
			return shortResponse(0x0C), 0, true
		}

		reserved, err := GtsStoreDefault.Lock(targetPID, pid)
		if err != nil {
			return storeError(moduleName, "exchange.asp", err)
		}
		if !reserved {
			// 晚了一步，已经被人换走
			return shortResponse(2), 0, true
		}

		if err := setPendingOp(pid, &GtsPendingOp{Kind: GtsPendingExchange, Record: upload, TargetPID: targetPID}); err != nil {
			// 已经占住的对手记录要放掉，否则那只宝可梦在租约到期前谁都换不走。
			if unlockErr := GtsStoreDefault.Unlock(targetPID); unlockErr != nil {
				logging.Error(moduleName, "exchange.asp: failed to release lock:", unlockErr.Error())
			}
			return storeError(moduleName, "exchange.asp", err)
		}

		// 直接把对手那条记录原样返回，客户端据此把宝可梦存进自己的游戏。
		return target.Encode(), 0, true

	// 交换完成（玩家已存档）。
	case "/worldexchange/exchange_finish.asp":
		if len(data) != 8 {
			logging.Warn(moduleName, "exchange_finish.asp: unexpected payload length", aurora.Cyan(len(data)))
			return nil, http.StatusBadRequest, true
		}

		op, err := takePendingOp(moduleName, pid, "exchange_finish.asp")
		if err != nil {
			return storeError(moduleName, "exchange_finish.asp", err)
		}
		if op == nil || op.Record == nil || op.TargetPID == 0 {
			return shortResponse(2), 0, true
		}

		// 交换成立：发起者名下清空，对手那行换成发起者上传的那只并标记待领取。
		// 两条写由存储层原子提交，这里不需要也不允许分步操作。
		committed, err := commitTrade(moduleName, op)
		if err != nil {
			// 和 post_finish 同理：这次没结算成功就把中间态放回去，
			// 让客户端重试或重启后的前滚还能把它补上。
			if restoreErr := setPendingOp(pid, op); restoreErr != nil {
				logging.Error(moduleName, "exchange_finish.asp: failed to restore pending state:", restoreErr.Error())
			}
			return storeError(moduleName, "exchange_finish.asp", err)
		}
		if !committed {
			return shortResponse(2), 0, true
		}

		logging.Info(moduleName, "Trade committed:", aurora.Cyan(pid), "->", aurora.Cyan(op.TargetPID))
		return shortResponse(1), 0, true

	// 对战塔（尚未实现）
	case "/battletower/info.asp",
		"/battletower/roomnum.asp",
		"/battletower/download.asp",
		"/battletower/upload.asp":
		logging.Warn(moduleName, "Battletower path is not implemented yet:", aurora.Cyan(path))
		return nil, http.StatusNotFound, true

	// Wi-Fi Plaza 等其它 /pokemondpds/ 子路径
	default:
		return nil, 0, false
	}
}
