package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"wwfc/database"
	"wwfc/gamestats/gts"
)

// 这些用例刻意只覆盖"不碰数据库"的路径：本机没有 Postgres，凡是要查库的
// 分支都在 nil pool 上 panic。能被测到而又有价值的是鉴权、参数校验、
// 以及把一行记录翻译成页面 JSON 的那层——后者最容易写错。

func TestGtsAdminPageIsServed(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/api/gts/ui", nil)
	recorder := httptest.NewRecorder()

	HandleGtsAdminPage(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); !strings.Contains(contentType, "text/html") {
		t.Fatalf("Content-Type = %q，期望 text/html", contentType)
	}

	body := recorder.Body.String()
	// 页面靠这三个 ID 挂数据，改名了要立刻发现，而不是等打开浏览器白屏。
	for _, id := range []string{`id="records-body"`, `id="trades-body"`, `id="c-listed"`} {
		if !strings.Contains(body, id) {
			t.Errorf("页面里找不到 %s", id)
		}
	}
}

func TestGtsAdminPageRejectsPost(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/api/gts/ui", nil)
	recorder := httptest.NewRecorder()

	HandleGtsAdminPage(recorder, request)

	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d，期望 405", recorder.Code)
	}
}

func TestGtsRecordsRequiresSecret(t *testing.T) {
	apiSecret = "test-secret"
	defer func() { apiSecret = "" }()

	request := httptest.NewRequest(http.MethodGet, "/api/gts/records", nil)
	recorder := httptest.NewRecorder()

	HandleGtsRecords(recorder, request)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d，期望 401", recorder.Code)
	}
}

// 参数不合法必须在碰数据库之前就返回，否则这两个分支会直接打穿到 nil pool。
func TestGtsRecordsRejectsInvalidQuery(t *testing.T) {
	apiSecret = "test-secret"
	defer func() { apiSecret = "" }()

	cases := []string{
		"/api/gts/records?secret=test-secret&state=bogus",
		"/api/gts/records?secret=test-secret&limit=0",
		"/api/gts/records?secret=test-secret&limit=abc",
		"/api/gts/records?secret=test-secret&offset=-1",
		"/api/gts/records?secret=test-secret&species=0",
		"/api/gts/records?secret=test-secret&pid=abc",
	}

	for _, target := range cases {
		recorder := httptest.NewRecorder()
		HandleGtsRecords(recorder, httptest.NewRequest(http.MethodGet, target, nil))
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s 状态码 = %d，期望 400", target, recorder.Code)
		}
	}
}

func TestGtsPageParamsClampsLimit(t *testing.T) {
	limit, offset, ok := gtsPageParams(map[string][]string{"limit": {"500"}, "offset": {"20"}})
	if !ok || limit != gtsPageMaxLimit || offset != 20 {
		t.Fatalf("limit/offset = %d/%d ok=%v，期望 %d/20 true", limit, offset, ok, gtsPageMaxLimit)
	}

	limit, offset, ok = gtsPageParams(nil)
	if !ok || limit != gtsPageDefaultLimit || offset != 0 {
		t.Fatalf("默认值 = %d/%d ok=%v，期望 %d/0 true", limit, offset, ok, gtsPageDefaultLimit)
	}
}

func TestFormatPIDMasksByDefault(t *testing.T) {
	cases := map[int64]string{
		1234567: "***4567",
		42:      "***42",
	}

	for pid, want := range cases {
		if got := formatPID(pid, false); got != want {
			t.Errorf("formatPID(%d, false) = %q，期望 %q", pid, got, want)
		}
	}

	if got := formatPID(1234567, true); got != "1234567" {
		t.Errorf("reveal 时应当原样返回，得到 %q", got)
	}
}

func TestMakeGtsRecordSpecDecodesRecord(t *testing.T) {
	record := &gts.GtsRecord{
		Species:           25,
		Gender:            uint8(gts.GenderMale),
		Level:             50,
		RequestedSpecies:  133,
		RequestedGender:   gts.GenderEither,
		RequestedMinLevel: 1,
		RequestedMaxLevel: 100,
		PID:               1234567,
		TrainerOT:         4242,
		TrainerCountry:    49,
		IsExchanged:       0x01,
		TimeDeposited:     gts.TimeToGtsTimestamp(time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)),
	}

	row := database.GtsRecordView{
		GtsRecordRow: database.GtsRecordRow{
			OwnerPID:         1234567,
			Data:             record.Encode(),
			Species:          25,
			Gender:           int16(gts.GenderMale),
			Level:            50,
			RequestedSpecies: 133,
			IsExchanged:      true,
		},
		AgeSeconds: 90,
	}

	spec := makeGtsRecordSpec(row, false)

	if spec.State != "claimed" {
		t.Errorf("state = %q，期望 claimed（is_exchanged 优先于占位）", spec.State)
	}
	if spec.Species != 25 || spec.Level != 50 || spec.Gender != int16(gts.GenderMale) {
		t.Errorf("宝可梦字段解错：species=%d level=%d gender=%d", spec.Species, spec.Level, spec.Gender)
	}
	if spec.Wants.Species != 133 || spec.Wants.MaxLevel != 100 {
		t.Errorf("愿望字段解错：%+v", spec.Wants)
	}
	if spec.TrainerOT != 4242 || spec.Country != 49 {
		t.Errorf("训练家字段解错：ot=%d country=%d", spec.TrainerOT, spec.Country)
	}
	if spec.OwnerPID != "***4567" {
		t.Errorf("owner_pid = %q，默认应当打码", spec.OwnerPID)
	}
	if spec.DepositedClock == "" {
		t.Errorf("应当输出玩家主机时钟，便于排查时间调错")
	}
}

func TestGtsStateOfReservation(t *testing.T) {
	reserver := int64(7654321)
	row := database.GtsRecordView{ReservedBy: &reserver}

	if state := gtsStateOf(row); state != "reserved" {
		t.Fatalf("state = %q，期望 reserved", state)
	}

	row.IsExchanged = true
	if state := gtsStateOf(row); state != "claimed" {
		t.Fatalf("state = %q，已换走时应当算 claimed", state)
	}
}

func TestMakeGtsRecordSpecSurvivesBrokenData(t *testing.T) {
	// 长度不对的原文会让 DecodeGtsRecord 失败，此时必须仍然返回一行，
	// 用派生列兜底并带上错误说明——坏数据也得让人在页面上看见。
	row := database.GtsRecordView{
		GtsRecordRow: database.GtsRecordRow{
			OwnerPID:         99,
			Data:             []byte{1, 2, 3},
			Species:          7,
			Level:            12,
			RequestedSpecies: 4,
		},
	}

	spec := makeGtsRecordSpec(row, false)
	if spec.DecodeError == "" {
		t.Fatal("期望带上 decode_error")
	}
	if spec.Species != 7 || spec.Wants.Species != 4 {
		t.Fatalf("派生列兜底失败：%+v", spec)
	}
}
