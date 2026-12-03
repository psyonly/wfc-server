package gamestats

import (
	"context"
	"errors"
	"time"
	"wwfc/database"
	"wwfc/gamestats/gts"
)

// pgGtsStore 把 database.Connection 适配成 gts.GtsStore。
//
// 放在 gamestats 包里而不是 database 包里，是为了保持依赖方向干净：
// 只能是 gamestats -> database 和 gamestats -> gts，database 不认识 gts。
// 适配层只做三件事：pid 宽度转换（int32 <-> int64）、记录编解码、超时控制。
type pgGtsStore struct {
	conn *database.Connection
}

// gtsStoreTimeout 是单次存储访问的上限。GTS 请求跑在 HTTP 路径上，
// 和同一个进程里的 TCP 会话抢资源，不能让一条慢 SQL 把整个 gamestats 挂住。
const gtsStoreTimeout = 2 * time.Second

var _ gts.GtsStore = (*pgGtsStore)(nil)

func newPGGtsStore(conn *database.Connection) *pgGtsStore {
	return &pgGtsStore{conn: conn}
}

// gtsRecordToRow 把一条记录摊成数据库行。data 用 Encode() 的结果，
// 派生列也从同一个结构体取，保证两边永远一致。
func gtsRecordToRow(record *gts.GtsRecord) database.GtsRecordRow {
	return database.GtsRecordRow{
		OwnerPID:         int64(record.PID),
		Data:             record.Encode(),
		Species:          int16(record.Species),
		Gender:           int16(record.Gender),
		Level:            int16(record.Level),
		RequestedSpecies: int16(record.RequestedSpecies),
		TrainerCountry:   int16(record.TrainerCountry),
		DepositedAtGts:   int64(record.TimeDeposited),
		ExchangedAtGts:   int64(record.TimeExchanged),
		IsExchanged:      record.IsExchanged != 0,
	}
}

// decodeGtsRow 从数据库行还原一条记录。以 data 为准，不用派生列。
func decodeGtsRow(row *database.GtsRecordRow) (*gts.GtsRecord, error) {
	return gts.DecodeGtsRecord(row.Data)
}

func (s *pgGtsStore) DataForUser(pid int32) (*gts.GtsRecord, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	row, err := s.conn.GetGtsRecord(ctx, int64(pid))
	if err != nil || row == nil {
		return nil, err
	}
	return decodeGtsRow(row)
}

func (s *pgGtsStore) Deposit(record *gts.GtsRecord) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.InsertGtsRecord(ctx, gtsRecordToRow(record))
}

func (s *pgGtsStore) CommitTrade(initiatorPID int32, incoming *gts.GtsRecord) (bool, error) {
	if incoming == nil {
		return false, errors.New("gts: commit trade with nil record")
	}

	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.CommitGtsTrade(ctx, int64(initiatorPID), gtsRecordToRow(incoming))
}

func (s *pgGtsStore) Delete(pid int32) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.DeleteGtsRecord(ctx, int64(pid))
}

func (s *pgGtsStore) Search(pid int32, species uint16, gender uint8, minLevel uint8, maxLevel uint8, country uint8, count int) ([]*gts.GtsRecord, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	rows, err := s.conn.SearchGtsRecords(ctx,
		int64(pid),
		int16(species),
		int16(gender),
		int16(minLevel),
		int16(maxLevel),
		int16(country),
		count,
	)
	if err != nil {
		return nil, err
	}

	records := make([]*gts.GtsRecord, 0, len(rows))
	for i := range rows {
		record, err := decodeGtsRow(&rows[i])
		if err != nil {
			// data 有 CHECK 保证是 292 字节，解不开说明库被人手动改坏了。
			// 宁可让这次搜索失败，也不要返回半条记录把客户端搞崩。
			return nil, err
		}
		records = append(records, record)
	}

	return records, nil
}

func (s *pgGtsStore) SetLastSearch(pid int32) error {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.SetGtsLastSearch(ctx, int64(pid), int64(gts.TimeToGtsTimestamp(time.Now().UTC())))
}

func (s *pgGtsStore) LastSearch(pid int32) (uint64, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	value, ok, err := s.conn.GetGtsLastSearch(ctx, int64(pid))
	return uint64(value), ok, err
}

func (s *pgGtsStore) Lock(pid int32, byPID int32) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.ReserveGtsRecord(ctx, int64(pid), int64(byPID), gts.ReservationTTL)
}

func (s *pgGtsStore) CheckLock(pid int32, byPID int32) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.IsGtsRecordFree(ctx, int64(pid), int64(byPID))
}

func (s *pgGtsStore) Unlock(pid int32) error {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.ReleaseGtsReservation(ctx, int64(pid))
}

func (s *pgGtsStore) ReleaseStaleLocks(maxAge time.Duration) (int, error) {
	// 回收是批量运维动作，不是请求路径，给的时间比单次访问宽一些。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	released, err := s.conn.ReleaseStaleGtsReservations(ctx, maxAge)
	return int(released), err
}

func (s *pgGtsStore) PutPending(op *gts.GtsPendingOp) error {
	if op.Record == nil {
		return errors.New("gts pending operation without a record")
	}

	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.PutGtsPending(ctx, database.GtsPendingRow{
		PID:       int64(op.PID),
		Kind:      op.Kind,
		Payload:   op.Record.Encode(),
		TargetPID: int64(op.TargetPID),
		// 列类型是 timestamp without time zone，写进去必须是 UTC 的墙钟值，
		// 否则读回来再跟 time.Now() 相减会差一个时区。
		CreatedAt: op.CreatedAt.UTC(),
	})
}

func (s *pgGtsStore) TakePending(pid int32) (*gts.GtsPendingOp, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	row, err := s.conn.TakeGtsPending(ctx, int64(pid))
	if err != nil || row == nil {
		return nil, err
	}
	return decodePendingRow(row)
}

func (s *pgGtsStore) ListPending() ([]*gts.GtsPendingOp, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	rows, err := s.conn.ListGtsPending(ctx)
	if err != nil {
		return nil, err
	}

	ops := make([]*gts.GtsPendingOp, 0, len(rows))
	for i := range rows {
		op, err := decodePendingRow(&rows[i])
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}

	return ops, nil
}

func (s *pgGtsStore) DeletePending(pid int32) error {
	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.DeleteGtsPending(ctx, int64(pid))
}

func (s *pgGtsStore) LogTrade(initiatorPID int32, incoming *gts.GtsRecord) error {
	if incoming == nil {
		return errors.New("gts: trade log without an incoming record")
	}

	ctx, cancel := context.WithTimeout(context.Background(), gtsStoreTimeout)
	defer cancel()

	return s.conn.AppendGtsTradeLog(ctx, database.GtsTradeLogRow{
		InitiatorPID:     int64(initiatorPID),
		TargetPID:        int64(incoming.PID),
		Species:          int16(incoming.Species),
		RequestedSpecies: int16(incoming.RequestedSpecies),
		Data:             incoming.Encode(),
	})
}

func decodePendingRow(row *database.GtsPendingRow) (*gts.GtsPendingOp, error) {
	record, err := gts.DecodeGtsRecord(row.Payload)
	if err != nil {
		return nil, err
	}

	return &gts.GtsPendingOp{
		PID:       int32(row.PID),
		Kind:      row.Kind,
		Record:    record,
		TargetPID: int32(row.TargetPID),
		CreatedAt: row.CreatedAt,
	}, nil
}
