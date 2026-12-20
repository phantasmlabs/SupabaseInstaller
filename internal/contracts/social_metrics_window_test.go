package contracts

import (
	"testing"
	"time"
)

func TestLoginReportRollingWindow(t *testing.T) {
	end := time.Date(2026, time.July, 31, 12, 0, 0, 0, time.UTC)
	var report LoginReport
	for i := 0; i < 31; i++ {
		for _, name := range []string{"wechat", "weibo", "alipay", "douyin", "tiktok", "taobao"} {
			report.Days = append(report.Days, LoginDay{Day: end.AddDate(0, 0, -i).Format(time.DateOnly), Provider: "custom:" + name, Logins: 2, Users: 1})
		}
	}
	if !report.Valid() {
		t.Fatal("full six-provider report rejected")
	}
	report.Days = append(report.Days, LoginDay{Day: "2026-06-30", Provider: "custom:wechat"})
	if report.Valid() {
		t.Fatal("accepted oversized report")
	}
}
