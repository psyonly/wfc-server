package gts

import (
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"
)

// capturedData 是真实主机抓包：Diamond/Pearl 启动 GTS 时 info.asp 的第二次请求
// （日志里 pid=1000110374，data=Sjsta-jcLgs=）。
// 这条向量把整条链路钉死了：校验和掩码、LCG 参数、种子拼法、密钥字节位置。
const capturedData = "Sjsta-jcLgs="

const capturedPID = 1000110374

func TestDecodeCapturedRequest(t *testing.T) {
	pid, payload, err := Gen4GTS.DecodeRequest(capturedData)
	if err != nil {
		t.Fatalf("DecodeRequest 失败: %v", err)
	}
	if pid != capturedPID {
		t.Errorf("pid = %d, 期望 %d", pid, capturedPID)
	}
	if len(payload) != 0 {
		t.Errorf("info.asp 的负载应为空, 实际 %d 字节: % x", len(payload), payload)
	}
}

func TestDecodeRejectsCorruptedData(t *testing.T) {
	// 把负载翻转一个 bit，校验和就不再自洽
	raw, err := base64.URLEncoding.DecodeString(capturedData)
	if err != nil {
		t.Fatalf("base64 解码失败: %v", err)
	}
	raw[len(raw)-1] ^= 0x01

	if _, _, err := Gen4GTS.DecodeRequest(base64.URLEncoding.EncodeToString(raw)); err == nil {
		t.Error("被篡改的数据应该报错，但解码成功了")
	}
}

func TestDecodeAcceptsUnpaddedBase64(t *testing.T) {
	payload := []byte{0x01, 0x02, 0x03, 0x04, 0x05}
	encoded := encodeRequest(Gen4GTS, 2000000001, payload)

	if _, _, err := Gen4GTS.DecodeRequest(encoded); err != nil {
		t.Fatalf("带填充的 base64 解码失败: %v", err)
	}
	if _, _, err := Gen4GTS.DecodeRequest(trimPadding(encoded)); err != nil {
		t.Fatalf("不带填充的 base64 解码失败: %v", err)
	}
}

func TestRoundTrip(t *testing.T) {
	cases := []struct {
		pid     int32
		payload []byte
	}{
		{pid: 1, payload: nil},
		{pid: 1000110374, payload: []byte{}},
		{pid: 2000000001, payload: []byte{0x01, 0x00, 0x02, 0xFF, 0x00}},
	}

	for _, tc := range cases {
		encoded := encodeRequest(Gen4GTS, tc.pid, tc.payload)

		pid, payload, err := Gen4GTS.DecodeRequest(encoded)
		if err != nil {
			t.Fatalf("pid=%d 解码失败: %v", tc.pid, err)
		}
		if pid != tc.pid {
			t.Errorf("pid = %d, 期望 %d", pid, tc.pid)
		}
		if len(payload) != len(tc.payload) {
			t.Fatalf("负载长度 = %d, 期望 %d", len(payload), len(tc.payload))
		}
		for i := range payload {
			if payload[i] != tc.payload[i] {
				t.Fatalf("负载第 %d 字节 = %#x, 期望 %#x", i, payload[i], tc.payload[i])
			}
		}
	}
}

func TestVerifyHash(t *testing.T) {
	const token = "0123456789abcdefghijklmnopqrstuv"

	// 独立算出来的向量: sha1("sAdeqWo3voLeC5r16DYv" + token)
	const expected = "04a5dbf856dd8be6045b8140135b609498ea4bd3"

	if !Gen4GTS.VerifyHash(expected, token) {
		t.Error("VerifyHash 拒绝了正确的哈希")
	}
	if Gen4GTS.VerifyHash("b5d0e2a1f2a2d5d0f4e0d4d0e1c9d0a4b8fbb0aa", token) {
		t.Error("VerifyHash 接受了错误的哈希")
	}
	// 哈希是大写时也应该通过
	if !Gen4GTS.VerifyHash("04A5DBF856DD8BE6045B8140135B609498EA4BD3", token) {
		t.Error("VerifyHash 应该忽略大小写")
	}
}

func TestGtsRecordRoundTrip(t *testing.T) {
	record := &GtsRecord{
		Species:           25,
		Gender:            1,
		Level:             42,
		RequestedSpecies:  133,
		RequestedGender:   2,
		RequestedMinLevel: 1,
		RequestedMaxLevel: 100,
		PID:               12345678,
		TrainerOT:         4242,
		TrainerCountry:    49,
		TrainerRegion:     1,
		TrainerClass:      3,
		TrainerVersion:    10,
		TrainerLanguage:   2,
		TimeDeposited:     TimeToGtsTimestamp(time.Date(2026, 10, 15, 22, 36, 0, 0, time.UTC)),
	}
	copy(record.PokemonData[:], []byte{0xAA, 0xBB, 0xCC})

	clone, err := DecodeGtsRecord(record.Encode())
	if err != nil {
		t.Fatalf("DecodeGtsRecord 失败: %v", err)
	}
	if clone.Species != record.Species || clone.Level != record.Level || clone.PID != record.PID {
		t.Errorf("往返后字段不一致: %+v", clone)
	}
	if clone.RequestedSpecies != record.RequestedSpecies || clone.TrainerOT != record.TrainerOT {
		t.Errorf("往返后字段不一致: %+v", clone)
	}
	if clone.PokemonData[0] != 0xAA || clone.TimeDeposited != record.TimeDeposited {
		t.Errorf("往返后二进制块不一致")
	}
	if !clone.Validate() {
		t.Error("合法记录没有通过 Validate")
	}
}

// ---------------------------------------------------------------------------
// 测试辅助：构造请求（服务端本身不需要加密，仅供回放/调试用）
// ---------------------------------------------------------------------------

// encodeRequest 按协议格式拼一个 &data= 出来。
func encodeRequest(c GtsCrypto, pid int32, payload []byte) string {
	plain := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(plain, uint32(pid))
	copy(plain[4:], payload)

	var sum int32
	for _, b := range plain {
		sum += int32(b)
	}

	checksum := sum ^ int32(c.ChecksumMask)
	rand := uint32(sum&0xFFFF) | uint32(sum)<<16

	out := make([]byte, 4+len(plain))
	binary.BigEndian.PutUint32(out, uint32(checksum))
	for i, b := range plain {
		rand = (rand*c.RngMul + c.RngAdd) % c.RngMod
		out[4+i] = b ^ byte(rand>>16)
	}

	return base64.URLEncoding.EncodeToString(out)
}

func trimPadding(data string) string {
	for len(data) > 0 && data[len(data)-1] == '=' {
		data = data[:len(data)-1]
	}
	return data
}
