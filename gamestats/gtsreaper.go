package gamestats

import (
	"sync"
	"time"
	"wwfc/gamestats/gts"
	"wwfc/logging"

	"github.com/logrusorgru/aurora/v3"
)

// gtsLockReaperInterval 是回收陈旧占位的检查间隔。
//
// 比 ReservationTTL 小一个量级就够了：回收晚一分钟，玩家就多等一分钟才能
// 取回自己的宝可梦；回收得太勤则每次都要扫一遍带条件的部分索引，没必要。
const gtsLockReaperInterval = time.Minute

var gtsLockReaperOnce sync.Once

// startGtsLockReaper 起一个后台循环，定期释放过期的交换占位。
//
// 为什么需要它：exchange.asp 占住对手的记录之后，如果玩家在存档那一步断开
// 或者直接退出游戏，那条记录会一直挂着 reserved_by，谁都换不走、主人也取不回，
// 只有等下一个想换的人来"抢"才会解开。没人抢的时候它就是死的。
//
// StartServer 在 reload 时会被调用第二次，用 Once 保证只有一个循环：多开不会
// 出错（回收是幂等的），只是白扫表和重复打日志。
func startGtsLockReaper() {
	gtsLockReaperOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(gtsLockReaperInterval)
			defer ticker.Stop()

			for range ticker.C {
				// 每轮重新取一次 store：注入发生在 StartServer 里，
				// 不能把接口值捕获成局部变量钉死。
				released, err := gts.GtsStoreDefault.ReleaseStaleLocks(gts.ReservationTTL)
				if err != nil {
					logging.Error("GTS", "Failed to release stale reservations:", err.Error())
					continue
				}
				if released > 0 {
					logging.Info("GTS", "Released", aurora.Cyan(released), "stale reservation(s)")
				}
			}
		}()
	})
}
