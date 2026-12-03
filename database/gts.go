package database

import (
	"context"
	"database/sql"
	"time"

	"github.com/jackc/pgx/v4"
)

// 第四世代 GTS (/pokemondpds/) 的持久化访问层。
//
// 这一层刻意不 import gamestats/gts：数据库只认字节和列，记录的业务语义
// 由上层用 DecodeGtsRecord 还原。这样 gts 包可以完全不知道数据库存在，
// 内存实现也还能留着给单测用。
//
// 所有方法都带 ctx：GTS 走的是 HTTP 请求路径，还在 gamestats 这个进程里
// 跟 TCP 会话抢资源，不允许一条慢 SQL 把整个进程挂住。

// GtsRecordRow 是 gts_records 里的一行。
//
// Data 是协议原文 292 字节，是单一事实来源；其余列都是从它派生出来的
// 查询投影，只用来支撑 search.asp 的筛选与排序。写入时两者必须来自
// 同一个 Encode 结果，否则改了一个字段却忘了改投影，就会搜不到。
type GtsRecordRow struct {
	OwnerPID         int64
	Data             []byte
	Species          int16
	Gender           int16
	Level            int16
	RequestedSpecies int16
	TrainerCountry   int16
	DepositedAtGts   int64
	ExchangedAtGts   int64
	IsExchanged      bool
}

// GtsPendingRow 是 gts_pending 里的一行：一条"已经对客户端承诺、但还没结算"
// 的操作。Payload 是 post/exchange 上传的 292 字节记录原文。
type GtsPendingRow struct {
	PID       int64
	Kind      string
	Payload   []byte
	TargetPID int64
	CreatedAt time.Time
}

// GtsTradeLogRow 是 gts_trade_log 里的一行：一笔已经成立的交换。
// Data 是交给对手的那只的记录原文，纠纷时靠它还原当时到底换了什么。
type GtsTradeLogRow struct {
	InitiatorPID     int64
	TargetPID        int64
	Species          int16
	RequestedSpecies int16
	Data             []byte
}

// GtsRecordFilter 是管理页列表的筛选条件，零值字段表示不限。
type GtsRecordFilter struct {
	// State 取 "" 全部 / "listed" 在架 / "reserved" 已被预定 / "claimed" 待领取。
	State   string
	Species int16
	PID     int64
	Limit   int
	Offset  int
}

// GtsRecordView 是给管理页看的记录，比 GtsRecordRow 多几个只读列。
//
// AgeSeconds 由 SQL 直接算出来，而不是让调用方拿 DepositedAt 去减 time.Now()：
// deposited_at 是"服务器收到寄放的时刻"，跟协议里的 deposited_at_gts（玩家 DS
// 的本地时钟，调错了就会算出负数）不是一回事。让数据库用同一个 now() 算差值，
// 时区问题就留在库里，不用在 Go 里猜。
type GtsRecordView struct {
	GtsRecordRow
	ReservedBy  *int64
	ReservedAt  *time.Time
	DepositedAt time.Time
	AgeSeconds  int64
}

// GtsTradeLogView 是流水列表的一行。
type GtsTradeLogView struct {
	ID               int64
	InitiatorPID     int64
	TargetPID        int64
	Species          int16
	RequestedSpecies int16
	Data             []byte
	AgeSeconds       int64
}

// GtsSummary 是管理页顶部那几个数字。
//
// Pending 不属于 gts_records，但它是"有没有残留中间态"的唯一指示物：
// 正常情况下每次 finish 都会把它删掉，长期大于 0 说明有请求半途而废。
type GtsSummary struct {
	Listed    int64
	Reserved  int64
	Claimed   int64
	Trades24h int64
	Pending   int64
}

const gtsRecordColumns = `owner_pid, data, species, gender, level, requested_species,
	trainer_country, deposited_at_gts, exchanged_at_gts, is_exchanged`

const (
	queryGtsGetRecord = `SELECT ` + gtsRecordColumns + ` FROM gts_records WHERE owner_pid = $1`

	// ON CONFLICT DO NOTHING 就是 "每个 pid 至多一条" 这条不变式的实现：
	// 影响行数为 0 表示名下已经有记录了，调用方据此回 0x0E。
	queryGtsInsertRecord = `
		INSERT INTO gts_records (
			owner_pid, data, species, gender, level, requested_species,
			trainer_country, deposited_at_gts, exchanged_at_gts, is_exchanged,
			deposited_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT (owner_pid) DO NOTHING`

	// 交换结算时覆盖对手那一行。两处条件和 queryGtsReserveRecord 保持一致：
	// 已经被换走（is_exchanged）的行不能再被覆盖，否则会把对手待领取的宝可梦冲掉。
	// 顺带在同一行上释放占位，省掉一次独立的 Unlock；version 自增，给将来的乐观锁留位置。
	queryGtsCommitTradeTarget = `
		UPDATE gts_records SET
			data = $2, species = $3, gender = $4, level = $5,
			requested_species = $6, trainer_country = $7,
			deposited_at_gts = $8, exchanged_at_gts = $9, is_exchanged = $10,
			reserved_by = NULL, reserved_at = NULL,
			version = version + 1, updated_at = CURRENT_TIMESTAMP
		WHERE owner_pid = $1 AND NOT is_exchanged`

	queryGtsDeleteRecord = `DELETE FROM gts_records WHERE owner_pid = $1`

	// $3 = 3 表示"性别不限"；否则按 (等于搜索值 OR 该记录无性别) 命中，
	// 与 gts.genderMatches 等价。$5 = 0 表示等级不设上限，$6 = 0 表示国家不限。
	queryGtsSearchRecords = `
		SELECT ` + gtsRecordColumns + `
		FROM gts_records
		WHERE NOT is_exchanged
		  AND owner_pid <> $1
		  AND species = $2
		  AND ($3 = 3 OR gender = $3 OR gender = 3)
		  AND level >= $4
		  AND ($5 = 0 OR level <= $5)
		  AND ($6 = 0 OR trainer_country = $6)
		ORDER BY deposited_at_gts DESC, owner_pid ASC
		LIMIT $7`

	queryGtsUpsertLastSearch = `
		INSERT INTO gts_last_search (pid, searched_at_gts, searched_at)
		VALUES ($1, $2, CURRENT_TIMESTAMP)
		ON CONFLICT (pid) DO UPDATE
			SET searched_at_gts = EXCLUDED.searched_at_gts,
			    searched_at = CURRENT_TIMESTAMP`

	queryGtsGetLastSearch = `SELECT searched_at_gts FROM gts_last_search WHERE pid = $1`

	// 占位（租约）：同一只被两个人同时选中时，只有影响行数为 1 的那个能继续。
	// 自己重复占位算成功；超过 ttl（$3 秒）的陈旧租约可以被别人抢走。
	// ttl 不写死在 SQL 里，是为了和 Go 侧的 gts.ReservationTTL 用同一个数。
	queryGtsReserveRecord = `
		UPDATE gts_records SET
			reserved_by = $2, reserved_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
		WHERE owner_pid = $1
		  AND NOT is_exchanged
		  AND (reserved_by IS NULL
		       OR reserved_by = $2
		       OR reserved_at < CURRENT_TIMESTAMP - make_interval(secs => $3::double precision))`

	queryGtsIsRecordFree = `SELECT reserved_by FROM gts_records WHERE owner_pid = $1`

	queryGtsReleaseReservation = `
		UPDATE gts_records SET
			reserved_by = NULL, reserved_at = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE owner_pid = $1`

	// 租约过期回收，$1 是秒数。顺带跳过 is_exchanged 的行：
	// 已经换走、等对手领取的那些记录上即便残留占位，也不影响任何流程。
	queryGtsReleaseStaleReservations = `
		UPDATE gts_records SET
			reserved_by = NULL, reserved_at = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE reserved_by IS NOT NULL
		  AND NOT is_exchanged
		  AND reserved_at < CURRENT_TIMESTAMP - make_interval(secs => $1::double precision)`

	queryGtsAppendTradeLog = `
		INSERT INTO gts_trade_log (
			initiator_pid, target_pid, species, requested_species, pokemon_data
		) VALUES ($1, $2, $3, $4, $5)`

	// 同一个 pid 重复 post.asp / exchange.asp 时覆盖旧的，只保留最后一次意图。
	queryGtsPutPending = `
		INSERT INTO gts_pending (pid, kind, payload, target_pid, created_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (pid) DO UPDATE SET
			kind = EXCLUDED.kind,
			payload = EXCLUDED.payload,
			target_pid = EXCLUDED.target_pid,
			created_at = EXCLUDED.created_at`

	// DELETE ... RETURNING 一条语句既是"读"也是"消费"：天然幂等、天然单消费者，
	// 不会出现两个并发请求各拿到一份中间态的情况。
	queryGtsTakePending = `
		DELETE FROM gts_pending WHERE pid = $1
		RETURNING pid, kind, payload, target_pid, created_at`

	queryGtsListPending = `
		SELECT pid, kind, payload, target_pid, created_at
		FROM gts_pending
		ORDER BY created_at`

	queryGtsDeletePending = `DELETE FROM gts_pending WHERE pid = $1`

	// ------------------------------------------------------------------
	// 管理页（api/gts.go）用的只读查询
	// ------------------------------------------------------------------

	// 列表和计数共用同一段 WHERE，免得两份条件日后改歪。
	//
	// 状态是从 is_exchanged 和 reserved_by 两个维度算出来的三态：直接把两个
	// 布尔丢给前端拼，一定会拼出"已换走但还占着"这种不存在的中间态。
	// $1 = state（'' 全部），$2 = species（0 不限），$3 = pid（0 不限）。
	//
	// 参数都写了显式类型，不让 PostgreSQL 从 `$3 = 0` 反推出 int4：
	// 管理页可能按一个大于 int32 的 pid 过滤，推断成 int4 会在编码阶段报错。
	gtsRecordListWhere = `
		WHERE ($1::text = '' OR
		       ($1::text = 'listed'   AND NOT is_exchanged AND reserved_by IS NULL) OR
		       ($1::text = 'reserved' AND NOT is_exchanged AND reserved_by IS NOT NULL) OR
		       ($1::text = 'claimed'  AND is_exchanged))
		  AND ($2::int2 = 0 OR species = $2::int2)
		  AND ($3::int8 = 0 OR owner_pid = $3::int8)`

	queryGtsListRecords = `
		SELECT ` + gtsRecordColumns + `,
			reserved_by, reserved_at,
			EXTRACT(EPOCH FROM (now() - deposited_at))::bigint
		FROM gts_records` + gtsRecordListWhere + `
		ORDER BY deposited_at DESC, owner_pid
		LIMIT $4 OFFSET $5`

	queryGtsCountRecords = `SELECT count(*) FROM gts_records` + gtsRecordListWhere

	// 流水按 id 倒序（bigserial 就是时间序），比按 created_at 稳：同一秒内的
	// 多笔成交也有确定的先后。
	queryGtsListTradeLog = `
		SELECT id, initiator_pid, target_pid, species, requested_species, pokemon_data,
			EXTRACT(EPOCH FROM (now() - created_at))::bigint
		FROM gts_trade_log
		WHERE ($1::int8 = 0 OR initiator_pid = $1::int8 OR target_pid = $1::int8)
		ORDER BY id DESC
		LIMIT $2 OFFSET $3`

	queryGtsCountTradeLog = `
		SELECT count(*) FROM gts_trade_log
		WHERE ($1::int8 = 0 OR initiator_pid = $1::int8 OR target_pid = $1::int8)`

	queryGtsSummary = `
		SELECT
			(SELECT count(*) FROM gts_records WHERE NOT is_exchanged AND reserved_by IS NULL),
			(SELECT count(*) FROM gts_records WHERE NOT is_exchanged AND reserved_by IS NOT NULL),
			(SELECT count(*) FROM gts_records WHERE is_exchanged),
			(SELECT count(*) FROM gts_trade_log WHERE created_at > now() - INTERVAL '24 hours'),
			(SELECT count(*) FROM gts_pending)`
)

// EnsureGtsTables 建好 GTS 相关的表。全部是 IF NOT EXISTS，可以反复执行。
//
// 主程序里 gpcm 已经在启动时跑 UpdateTables()，但各模块是并发起来的，
// gamestats 可能先于 gpcm 拿到连接，所以这里单独保证一次。
func (c *Connection) EnsureGtsTables(ctx context.Context) error {
	_, err := c.pool.Exec(ctx, gtsSchema)
	return err
}

func scanGtsRecordRow(row pgx.Row) (*GtsRecordRow, error) {
	record := &GtsRecordRow{}
	err := row.Scan(
		&record.OwnerPID,
		&record.Data,
		&record.Species,
		&record.Gender,
		&record.Level,
		&record.RequestedSpecies,
		&record.TrainerCountry,
		&record.DepositedAtGts,
		&record.ExchangedAtGts,
		&record.IsExchanged,
	)
	if err != nil {
		return nil, err
	}
	return record, nil
}

// GetGtsRecord 返回该 pid 名下的记录，没有则返回 (nil, nil)。
func (c *Connection) GetGtsRecord(ctx context.Context, pid int64) (*GtsRecordRow, error) {
	record, err := scanGtsRecordRow(c.pool.QueryRow(ctx, queryGtsGetRecord, pid))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return record, nil
}

// InsertGtsRecord 插入一条新记录。返回 false 表示该 pid 名下已经有记录了。
func (c *Connection) InsertGtsRecord(ctx context.Context, record GtsRecordRow) (bool, error) {
	tag, err := c.pool.Exec(ctx, queryGtsInsertRecord,
		record.OwnerPID,
		record.Data,
		record.Species,
		record.Gender,
		record.Level,
		record.RequestedSpecies,
		record.TrainerCountry,
		record.DepositedAtGts,
		record.ExchangedAtGts,
		record.IsExchanged,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// CommitGtsTrade 在一个事务里结算一笔交换。
//
// 交换是守恒操作，"发起者那行动作"和"对手那行被覆盖"必须同生共死：分开写的话，
// 中间断电会凭空多出或少掉一只宝可梦。这里刻意不提供单独覆盖一行的公开方法，
// 就是不给调用方写错的机会。
//
// record.OwnerPID 是目标（对手）的 pid。返回 false 表示目标那一行已经不在了，
// 或者已经被别人换走——两种情况都会回滚，发起者的记录不会被删掉。
func (c *Connection) CommitGtsTrade(ctx context.Context, initiatorPID int64, record GtsRecordRow) (bool, error) {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	// 提前 return 或 panic 时兜底回滚；Commit 之后再 Rollback 只会返回 ErrTxClosed。
	defer func() { _ = tx.Rollback(ctx) }()

	// 发起者名下本来就可能没有记录（直接交换，没有先寄放），所以不看影响行数。
	if _, err := tx.Exec(ctx, queryGtsDeleteRecord, initiatorPID); err != nil {
		return false, err
	}

	tag, err := tx.Exec(ctx, queryGtsCommitTradeTarget,
		record.OwnerPID,
		record.Data,
		record.Species,
		record.Gender,
		record.Level,
		record.RequestedSpecies,
		record.TrainerCountry,
		record.DepositedAtGts,
		record.ExchangedAtGts,
		record.IsExchanged,
	)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		// 目标行没了或已被换走：函数返回，defer 会把这半笔交换回滚掉。
		return false, nil
	}

	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// DeleteGtsRecord 删除该 pid 名下的记录。返回 false 表示本来就没有。
func (c *Connection) DeleteGtsRecord(ctx context.Context, pid int64) (bool, error) {
	tag, err := c.pool.Exec(ctx, queryGtsDeleteRecord, pid)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// SearchGtsRecords 按 search.asp 的条件查出至多 limit 条在架记录。
func (c *Connection) SearchGtsRecords(ctx context.Context, searcherPID int64, species int16, gender int16, minLevel int16, maxLevel int16, country int16, limit int) ([]GtsRecordRow, error) {
	rows, err := c.pool.Query(ctx, queryGtsSearchRecords,
		searcherPID, species, gender, minLevel, maxLevel, country, int64(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []GtsRecordRow
	for rows.Next() {
		record := GtsRecordRow{}
		err := rows.Scan(
			&record.OwnerPID,
			&record.Data,
			&record.Species,
			&record.Gender,
			&record.Level,
			&record.RequestedSpecies,
			&record.TrainerCountry,
			&record.DepositedAtGts,
			&record.ExchangedAtGts,
			&record.IsExchanged,
		)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}

	return records, rows.Err()
}

// SetGtsLastSearch 记录玩家最近一次搜索的 GTS 时间戳。
func (c *Connection) SetGtsLastSearch(ctx context.Context, pid int64, searchedAtGts int64) error {
	_, err := c.pool.Exec(ctx, queryGtsUpsertLastSearch, pid, searchedAtGts)
	return err
}

// GetGtsLastSearch 返回玩家最近一次搜索的 GTS 时间戳。
func (c *Connection) GetGtsLastSearch(ctx context.Context, pid int64) (int64, bool, error) {
	var searchedAt int64
	err := c.pool.QueryRow(ctx, queryGtsGetLastSearch, pid).Scan(&searchedAt)
	if err == pgx.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return searchedAt, true, nil
}

// ReserveGtsRecord 把 pid 名下的记录占给 byPID，租约 ttl。
// 返回 false 表示已经被别人占着且租约还没过期。
func (c *Connection) ReserveGtsRecord(ctx context.Context, pid int64, byPID int64, ttl time.Duration) (bool, error) {
	tag, err := c.pool.Exec(ctx, queryGtsReserveRecord, pid, byPID, ttl.Seconds())
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseStaleGtsReservations 清掉超过 ttl 还没结算的占位，返回清掉的条数。
//
// 没有这个兜底，玩家点了交换又中途退出，那只宝可梦要等别人来抢才会解锁；
// 而没人抢的时候，它就一直挂在"被预定"状态，主人也取不回来。
func (c *Connection) ReleaseStaleGtsReservations(ctx context.Context, ttl time.Duration) (int64, error) {
	tag, err := c.pool.Exec(ctx, queryGtsReleaseStaleReservations, ttl.Seconds())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// AppendGtsTradeLog 追加一条成功交换的流水。只追加，不修改、不删除。
func (c *Connection) AppendGtsTradeLog(ctx context.Context, entry GtsTradeLogRow) error {
	_, err := c.pool.Exec(ctx, queryGtsAppendTradeLog,
		entry.InitiatorPID,
		entry.TargetPID,
		entry.Species,
		entry.RequestedSpecies,
		entry.Data,
	)
	return err
}

// IsGtsRecordFree 判断 pid 名下的记录能否被 byPID 操作。记录不存在时也算"可以"，
// 调用方随后会走到删除失败的分支。
func (c *Connection) IsGtsRecordFree(ctx context.Context, pid int64, byPID int64) (bool, error) {
	var reservedBy sql.NullInt64
	err := c.pool.QueryRow(ctx, queryGtsIsRecordFree, pid).Scan(&reservedBy)
	if err == pgx.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !reservedBy.Valid || reservedBy.Int64 == byPID, nil
}

// ReleaseGtsReservation 释放占位。
func (c *Connection) ReleaseGtsReservation(ctx context.Context, pid int64) error {
	_, err := c.pool.Exec(ctx, queryGtsReleaseReservation, pid)
	return err
}

// PutGtsPending 保存（覆盖）一个 pid 的中间态。
func (c *Connection) PutGtsPending(ctx context.Context, pending GtsPendingRow) error {
	_, err := c.pool.Exec(ctx, queryGtsPutPending,
		pending.PID,
		pending.Kind,
		pending.Payload,
		pending.TargetPID,
		pending.CreatedAt,
	)
	return err
}

// TakeGtsPending 取走并删除中间态。没有则返回 (nil, nil)。
func (c *Connection) TakeGtsPending(ctx context.Context, pid int64) (*GtsPendingRow, error) {
	pending := &GtsPendingRow{}
	err := c.pool.QueryRow(ctx, queryGtsTakePending, pid).Scan(
		&pending.PID,
		&pending.Kind,
		&pending.Payload,
		&pending.TargetPID,
		&pending.CreatedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return pending, nil
}

// ListGtsPending 列出全部中间态，供启动时前滚。
func (c *Connection) ListGtsPending(ctx context.Context) ([]GtsPendingRow, error) {
	rows, err := c.pool.Query(ctx, queryGtsListPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pendings []GtsPendingRow
	for rows.Next() {
		pending := GtsPendingRow{}
		err := rows.Scan(
			&pending.PID,
			&pending.Kind,
			&pending.Payload,
			&pending.TargetPID,
			&pending.CreatedAt,
		)
		if err != nil {
			return nil, err
		}
		pendings = append(pendings, pending)
	}

	return pendings, rows.Err()
}

// DeleteGtsPending 删除中间态。
func (c *Connection) DeleteGtsPending(ctx context.Context, pid int64) error {
	_, err := c.pool.Exec(ctx, queryGtsDeletePending, pid)
	return err
}

// ListGtsRecords 按管理页的筛选条件列出记录，同时返回满足条件的总数。
//
// 这里刻意不复用 SearchGtsRecords：那条是"玩家搜索"的语义，必须带种族、
// 必须排除搜索者自己、只看 NOT is_exchanged。拿它当管理列表用，待领取的
// 那批（is_exchanged = true）会整个消失——偏偏那是最需要盯的部分。
func (c *Connection) ListGtsRecords(ctx context.Context, filter GtsRecordFilter) ([]GtsRecordView, int64, error) {
	var total int64
	err := c.pool.QueryRow(ctx, queryGtsCountRecords,
		filter.State, filter.Species, filter.PID,
	).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	rows, err := c.pool.Query(ctx, queryGtsListRecords,
		filter.State, filter.Species, filter.PID, int64(filter.Limit), int64(filter.Offset),
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var views []GtsRecordView
	for rows.Next() {
		view := GtsRecordView{}
		var reservedBy sql.NullInt64
		var reservedAt sql.NullTime

		err := rows.Scan(
			&view.OwnerPID,
			&view.Data,
			&view.Species,
			&view.Gender,
			&view.Level,
			&view.RequestedSpecies,
			&view.TrainerCountry,
			&view.DepositedAtGts,
			&view.ExchangedAtGts,
			&view.IsExchanged,
			&reservedBy,
			&reservedAt,
			&view.AgeSeconds,
		)
		if err != nil {
			return nil, 0, err
		}

		if reservedBy.Valid {
			value := reservedBy.Int64
			view.ReservedBy = &value
		}
		if reservedAt.Valid {
			value := reservedAt.Time
			view.ReservedAt = &value
		}

		views = append(views, view)
	}

	return views, total, rows.Err()
}

// ListGtsTradeLog 按参与方查流水，pid 为 0 表示不限。
func (c *Connection) ListGtsTradeLog(ctx context.Context, pid int64, limit int, offset int) ([]GtsTradeLogView, int64, error) {
	var total int64
	err := c.pool.QueryRow(ctx, queryGtsCountTradeLog, pid).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	rows, err := c.pool.Query(ctx, queryGtsListTradeLog, pid, int64(limit), int64(offset))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var views []GtsTradeLogView
	for rows.Next() {
		view := GtsTradeLogView{}
		err := rows.Scan(
			&view.ID,
			&view.InitiatorPID,
			&view.TargetPID,
			&view.Species,
			&view.RequestedSpecies,
			&view.Data,
			&view.AgeSeconds,
		)
		if err != nil {
			return nil, 0, err
		}
		views = append(views, view)
	}

	return views, total, rows.Err()
}

// GtsSummary 用一条语句取回管理页顶部的几个数字。
//
// 分成五次查询也能跑，但那样五次要落在五个不同的事务快照上，页面上会
// 出现"在架 3 + 待领取 2 = 总数 4"这种自相矛盾的读数。
func (c *Connection) GtsSummary(ctx context.Context) (GtsSummary, error) {
	summary := GtsSummary{}
	err := c.pool.QueryRow(ctx, queryGtsSummary).Scan(
		&summary.Listed,
		&summary.Reserved,
		&summary.Claimed,
		&summary.Trades24h,
		&summary.Pending,
	)
	if err != nil {
		return GtsSummary{}, err
	}
	return summary, nil
}
