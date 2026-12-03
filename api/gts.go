package api

import (
	"context"
	_ "embed"
	"net/http"
	"net/url"
	"strconv"
	"time"
	"wwfc/database"
	"wwfc/gamestats/gts"
	"wwfc/logging"
)

// GTS 控制台：三个只读接口 + 一个自带的前端页面。
//
// 放在 api 包而不是 gamestats，是因为 gamestats 不需要知道有人在看它的数据，
// 而 api 里已经有一套现成的鉴权、JSON 与 OPTIONS 处理。解码这一步也放在这里，
// 于是 database 依然只认字节，gts 依然不知道数据库存在——各层的职责没有被
// 一个页面撬开。
//
// 全部只读，刻意不提供"强制取回 / 强制删除"：那会绕过 GTS 的状态机
// （占位、pending、事务），让玩家本地存档和服务端立刻对不上，而且是最难查的
// 那种对不上。真要干预，走 SQL 再重启让它前滚。

const gtsAPITimeout = 5 * time.Second

const (
	gtsPageDefaultLimit = 50
	gtsPageMaxLimit     = 100
)

type gtsSummarySpec struct {
	Listed    int64 `json:"listed"`
	Reserved  int64 `json:"reserved"`
	Claimed   int64 `json:"claimed"`
	Trades24h int64 `json:"trades_24h"`
	Pending   int64 `json:"pending"`
	Total     int64 `json:"total"`
}

type gtsWantsSpec struct {
	Species  int16 `json:"species"`
	Gender   int16 `json:"gender"`
	MinLevel int16 `json:"min_level"`
	MaxLevel int16 `json:"max_level"`
}

type gtsRecordSpec struct {
	OwnerPID    string       `json:"owner_pid"`
	Species     int16        `json:"species"`
	Gender      int16        `json:"gender"`
	Level       int16        `json:"level"`
	TrainerOT   int16        `json:"trainer_ot"`
	Country     int16        `json:"country"`
	Wants       gtsWantsSpec `json:"wants"`
	State       string       `json:"state"`
	ReservedBy  string       `json:"reserved_by,omitempty"`
	AgeSeconds  int64        `json:"age_seconds"`
	DepositedAt string       `json:"deposited_at,omitempty"`

	// DepositedClock 是记录里那份"玩家主机时钟"。服务器收到的时刻（上面的
	// DepositedAt）才是排障依据，但两者的差值正好能看出玩家的 DS 时间是不是
	// 调错了——那会让"刚寄放的宝可梦搜不到"。
	DepositedClock string `json:"deposited_clock,omitempty"`

	// DecodeError 只在这行原文解不开时出现。此时其余字段取自派生列，
	// 记录依然会出现在列表里：页面看得见，才有人去修。
	DecodeError string `json:"decode_error,omitempty"`
}

type gtsRecordsResponse struct {
	Total  int64           `json:"total"`
	Limit  int             `json:"limit"`
	Offset int             `json:"offset"`
	Items  []gtsRecordSpec `json:"items"`
}

type gtsTradeSpec struct {
	ID            int64  `json:"id"`
	InitiatorPID  string `json:"initiator_pid"`
	TargetPID     string `json:"target_pid"`
	Species       int16  `json:"species"`
	Level         int16  `json:"level"`
	Gender        int16  `json:"gender"`
	WantedSpecies int16  `json:"wanted_species"`
	AgeSeconds    int64  `json:"age_seconds"`
}

type gtsTradesResponse struct {
	Total  int64          `json:"total"`
	Limit  int            `json:"limit"`
	Offset int            `json:"offset"`
	Items  []gtsTradeSpec `json:"items"`
}

// HandleGtsSummary 返回顶部的几个数字。
func HandleGtsSummary(w http.ResponseWriter, r *http.Request) {
	if _, err := parseGet(r, w, RoleAdmin); err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), gtsAPITimeout)
	defer cancel()

	summary, err := db.GtsSummary(ctx)
	if err != nil {
		logging.Error("API", "GTS summary query failed:", err.Error())
		replyError(w, http.StatusInternalServerError, APIErrorDatabase)
		return
	}

	replyOK(w, gtsSummarySpec{
		Listed:    summary.Listed,
		Reserved:  summary.Reserved,
		Claimed:   summary.Claimed,
		Trades24h: summary.Trades24h,
		Pending:   summary.Pending,
		Total:     summary.Listed + summary.Reserved + summary.Claimed,
	})
}

// HandleGtsRecords 列出寄放记录。
//
// 参数：state=listed|reserved|claimed，species，pid，limit，offset，reveal。
func HandleGtsRecords(w http.ResponseWriter, r *http.Request) {
	query, err := parseGet(r, w, RoleAdmin)
	if err != nil {
		return
	}

	state := query.Get("state")
	switch state {
	case "", "listed", "reserved", "claimed":
	default:
		replyError(w, http.StatusBadRequest, APIErrorInvalidQuery)
		return
	}

	filter := database.GtsRecordFilter{State: state}

	if value := query.Get("species"); value != "" {
		parsed, err := strconv.ParseUint(value, 10, 16)
		if err != nil || parsed == 0 {
			replyError(w, http.StatusBadRequest, APIErrorInvalidQuery)
			return
		}
		filter.Species = int16(parsed)
	}

	if value := query.Get("pid"); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			replyError(w, http.StatusBadRequest, APIErrorInvalidQuery)
			return
		}
		filter.PID = parsed
	}

	limit, offset, ok := gtsPageParams(query)
	if !ok {
		replyError(w, http.StatusBadRequest, APIErrorInvalidQuery)
		return
	}
	filter.Limit = limit
	filter.Offset = offset

	ctx, cancel := context.WithTimeout(r.Context(), gtsAPITimeout)
	defer cancel()

	rows, total, err := db.ListGtsRecords(ctx, filter)
	if err != nil {
		logging.Error("API", "GTS record list failed:", err.Error())
		replyError(w, http.StatusInternalServerError, APIErrorDatabase)
		return
	}

	reveal := query.Get("reveal") == "1"
	items := make([]gtsRecordSpec, 0, len(rows))
	for _, row := range rows {
		items = append(items, makeGtsRecordSpec(row, reveal))
	}

	replyOK(w, gtsRecordsResponse{Total: total, Limit: limit, Offset: offset, Items: items})
}

// HandleGtsTrades 列出成交流水。参数：pid（参与方，任一侧）、limit、offset、reveal。
func HandleGtsTrades(w http.ResponseWriter, r *http.Request) {
	query, err := parseGet(r, w, RoleAdmin)
	if err != nil {
		return
	}

	pid := int64(0)
	if value := query.Get("pid"); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			replyError(w, http.StatusBadRequest, APIErrorInvalidQuery)
			return
		}
		pid = parsed
	}

	limit, offset, ok := gtsPageParams(query)
	if !ok {
		replyError(w, http.StatusBadRequest, APIErrorInvalidQuery)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), gtsAPITimeout)
	defer cancel()

	rows, total, err := db.ListGtsTradeLog(ctx, pid, limit, offset)
	if err != nil {
		logging.Error("API", "GTS trade log query failed:", err.Error())
		replyError(w, http.StatusInternalServerError, APIErrorDatabase)
		return
	}

	reveal := query.Get("reveal") == "1"
	items := make([]gtsTradeSpec, 0, len(rows))
	for _, row := range rows {
		item := gtsTradeSpec{
			ID:            row.ID,
			InitiatorPID:  formatPID(row.InitiatorPID, reveal),
			TargetPID:     formatPID(row.TargetPID, reveal),
			Species:       row.Species,
			WantedSpecies: row.RequestedSpecies,
			AgeSeconds:    row.AgeSeconds,
		}

		// 流水里存的是"交给对手的那只"的原文，等级和性别只有它有。
		// 解不开就让它们保持 0，不要因此把整行丢掉——流水本身还有价值。
		if record, err := gts.DecodeGtsRecord(row.Data); err == nil {
			item.Level = int16(record.Level)
			item.Gender = int16(record.Gender)
		}

		items = append(items, item)
	}

	replyOK(w, gtsTradesResponse{Total: total, Limit: limit, Offset: offset, Items: items})
}

//go:embed gts_admin.html
var gtsAdminHTML []byte

// HandleGtsAdminPage 返回控制台页面本身。
//
// 不需要 secret：这个文件只是代码，不含任何数据；数据全部由上面三个接口
// 取，而那些接口是要鉴权的。secret 由页面存在 localStorage 里，每次请求
// 带在查询串上——和这个仓库里现有的 /api/* 一致。也因此别把 secret 直接
// 拼进 URL 分享出去，它会跟着出现在任何记录请求地址的地方。
func HandleGtsAdminPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex")
	_, _ = w.Write(gtsAdminHTML)
}

// gtsPageParams 解析 limit/offset，limit 封顶 100。
func gtsPageParams(query url.Values) (limit int, offset int, ok bool) {
	limit = gtsPageDefaultLimit

	if value := query.Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 {
			return 0, 0, false
		}
		if parsed > gtsPageMaxLimit {
			parsed = gtsPageMaxLimit
		}
		limit = parsed
	}

	if value := query.Get("offset"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			return 0, 0, false
		}
		offset = parsed
	}

	return limit, offset, true
}

// gtsStateOf 把两个布尔维度折成页面能直接显示的三态。
// claimed 优先：已经换走的记录即便残留占位，对玩家而言也是"待领取"。
func gtsStateOf(row database.GtsRecordView) string {
	switch {
	case row.IsExchanged:
		return "claimed"
	case row.ReservedBy != nil:
		return "reserved"
	default:
		return "listed"
	}
}

func makeGtsRecordSpec(row database.GtsRecordView, reveal bool) gtsRecordSpec {
	spec := gtsRecordSpec{
		OwnerPID:    formatPID(row.OwnerPID, reveal),
		Species:     row.Species,
		Gender:      row.Gender,
		Level:       row.Level,
		Country:     row.TrainerCountry,
		State:       gtsStateOf(row),
		AgeSeconds:  row.AgeSeconds,
		DepositedAt: row.DepositedAt.Format("2006-01-02 15:04:05"),
		Wants: gtsWantsSpec{
			Species: row.RequestedSpecies,
		},
	}

	if row.ReservedBy != nil {
		spec.ReservedBy = formatPID(*row.ReservedBy, reveal)
	}

	record, err := gts.DecodeGtsRecord(row.Data)
	if err != nil {
		spec.DecodeError = err.Error()
		return spec
	}

	// 派生列只覆盖搜索用得到的几个字段，性别/等级范围、训练家 OT、国家
	// 这些只有原文里有，所以以解码结果为准（两者本应一致，不一致就是写坏了）。
	spec.Species = int16(record.Species)
	spec.Gender = int16(record.Gender)
	spec.Level = int16(record.Level)
	spec.Country = int16(record.TrainerCountry)
	spec.TrainerOT = int16(record.TrainerOT)
	spec.Wants = gtsWantsSpec{
		Species:  int16(record.RequestedSpecies),
		Gender:   int16(record.RequestedGender),
		MinLevel: int16(record.RequestedMinLevel),
		MaxLevel: int16(record.RequestedMaxLevel),
	}

	if clock, ok := gts.GtsTimestampToTime(record.TimeDeposited); ok {
		spec.DepositedClock = clock.Format("2006-01-02 15:04:05")
	}

	return spec
}

// formatPID 默认只留后四位。
//
// PID 是主机身份、配合训练家名就是玩家标识，而这个页面很可能被截图、被投屏、
// 被共享给不相关的人。默认打码，?reveal=1 才给完整值。
func formatPID(pid int64, reveal bool) string {
	value := strconv.FormatInt(pid, 10)
	if reveal {
		return value
	}
	if len(value) <= 4 {
		return "***" + value
	}
	return "***" + value[len(value)-4:]
}
