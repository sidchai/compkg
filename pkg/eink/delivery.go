package eink

import (
	"errors"
	"fmt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"regexp"
	"strconv"
	"strings"
)

var identifier = regexp.MustCompile("^[a-zA-Z0-9_.-]+$")
var cmdPattern = regexp.MustCompile("^[0-9]{10}[a-zA-Z0-9_.-]{1,13}$")

const NoFactoryProtocol = "等待硬件提供恢复出厂指令格式"
const NeedFirmware = "等待支持事件22的固件"

func Encode(d Detail, now int64) (string, error) {
	if d.CoverID <= 0 || d.Version <= 0 || !identifier.MatchString(d.DeviceNo) || len(d.DeviceNo) > 50 || !cmdPattern.MatchString(d.Command) || Number(d.Command[:10]) == 0 ||
		!identifier.MatchString(d.FileName) || len(d.FileName) > 50 || strings.HasPrefix(d.FileName, ".") || strings.Contains(d.FileName, "..") || !strings.Contains(d.FileName, ".") || strings.HasSuffix(d.FileName, ".") || d.Strategy != Idle && d.Strategy != Immediate {
		return "", Invalid
	}
	mode := 1
	if d.Strategy == Idle {
		mode = 0
	}
	s := fmt.Sprintf("S_event;%s;%d;0,22,%s,%d,%d,%s,792,528,209088,%d,%d", d.DeviceNo, now, d.Command, d.CoverID, d.Version, d.FileName, d.CRC, mode)
	if len(s)+len("+MSG:") > 255 {
		return "", Invalid
	}
	return s, nil
}

type Transmission struct {
	ID                                                      int64
	DetailID                                                int64
	DeviceNo, JobID, Kind, Creator, Origin, Parent, Command string
	Company, Sent                                           int64
	Attempt                                                 int
}

func (Transmission) TableName() string { return "eink_transmission" }

// SendDue serializes the timer, heartbeat wakeup, cancellation and receipt.
// send must synchronously return the result of the actual connection write.
func SendDue(db *gorm.DB, id, now int64, supported func(string) bool, send func(string, string) error) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var ref Detail
		if e := tx.Select("device_no").Where("id=?", id).Take(&ref).Error; e != nil {
			return e
		}
		t, e := TargetOne(Lock(tx), ref.DeviceNo)
		if e != nil && e != Denied {
			return e
		}
		var d Detail
		if e = Lock(tx).Where("id=?", id).Take(&d).Error; e != nil {
			return e
		}
		if !d.Active || d.NextAt > now {
			return nil
		}
		switch {
		case !d.Matches(t):
			d.Stop("SKIPPED", "配置或归属已变更", now)
		case d.Expires <= now:
			d.Stop("EXPIRED", "下发任务已过期", now)
		case d.Accepted != nil:
			return nil
		case d.Attempts == 0 && t.Applied() && !d.Recovery:
			d.Stop("SKIPPED", "已生效", now)
		case d.Attempts >= 4:
			reason := "等待设备回复超时"
			if d.Reason == "BUSY" {
				reason = "设备忙，重试耗尽"
			}
			d.Stop("FAILED", reason, now)
		case d.WaitOnline || t.Online != 1:
			d.WaitOnline = true
			// next_at was already due. The first valid heartbeat may resume it immediately.
		case d.CoverID == 0:
			d.Reason = NoFactoryProtocol
			d.NextAt = now + 300
		case !supported(t.Firmware):
			d.Reason = NeedFirmware
			d.NextAt = now + 60
		default:
			v, e := File(tx, d.Company, d.CoverID, d.Version)
			var invalidFile Problem
			if e != nil && !errors.Is(e, gorm.ErrRecordNotFound) && !errors.As(e, &invalidFile) {
				return e
			}
			if e != nil || v.CRC != d.CRC || v.FileName != d.FileName {
				d.Stop("FAILED", "封面文件不可用", now)
				break
			}
			var j Job
			if e = tx.Where("id=?", d.JobID).Take(&j).Error; e != nil {
				return e
			}
			if d.Command == "" {
				d.Command = ID(now) + "e" + strconv.FormatInt(d.ID, 36)
			}
			message, e := Encode(d, now)
			if e != nil {
				d.Stop("FAILED", "封面指令参数不合法", now)
				break
			}
			if e = send(t.DeviceNo, message); e != nil {
				return e
			}
			d.Sent = ptr(now)
			d.Attempts++
			d.Dispatch = "SENT"
			d.NextAt = now + 32
			d.Reason = ""
			if e = tx.Create(&Transmission{DetailID: d.ID, DeviceNo: t.DeviceNo, JobID: j.ID, Kind: j.Kind, Creator: j.Creator, Origin: j.Origin, Parent: j.Parent, Command: d.Command, Company: d.Company, Sent: now, Attempt: d.Attempts}).Error; e != nil {
				return e
			}
		}
		return tx.Save(&d).Error
	})
}

// Sent stores the latest retry for reporting. The immutable command timestamp
// is the earliest instant from which a live heartbeat can prove this command.
func (d Detail) issued() int64 {
	if d.Sent == nil {
		return 0
	}
	if len(d.Command) >= 11 {
		if n := Number(d.Command[:10]); n > 0 && n <= *d.Sent {
			return n
		}
	}
	return *d.Sent
}
func confirm(tx *gorm.DB, t Target, cid, ver, ts, detail, now int64) error {
	if ts < t.Observed || detail > 0 && detail < t.LastDetail {
		return nil
	}
	same := t.Trusted && t.ActualID == cid && t.ActualVersion == ver
	when := now
	if same {
		when = t.Confirmed
	}
	state := Display{DeviceID: t.DeviceID, Company: t.Company, Epoch: t.Epoch, CoverID: cid, Version: ver, Trusted: true, Confirmed: when, Observed: ts, LastDetail: max(detail, t.LastDetail)}
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&state).Error
}
func received(d *Detail, status string, now int64) {
	if !d.Active {
		return
	}
	if d.Dispatch == "ACCEPTED" && (status == "BUSY" || status == "REJECTED") {
		return
	}
	switch status {
	case "BUSY":
		d.Reason = "BUSY"
		if d.Attempts >= 4 {
			d.Stop("FAILED", "设备忙，重试耗尽", now)
		}
	case "REJECTED":
		d.Stop("FAILED", "设备拒绝指令", now)
	case "ACCEPTED", "SUCCESS", "FAILED":
		if d.Accepted == nil {
			d.Accepted = ptr(now)
		}
		d.Dispatch = "ACCEPTED"
		d.Reason = ""
		if status == "SUCCESS" {
			d.Applied = ptr(now)
			d.Apply = ptr("SUCCESS")
			d.Stop("ACCEPTED", "", now)
		}
		if status == "FAILED" {
			d.Apply = ptr("FAILED")
			d.Stop("ACCEPTED", "设备执行失败，未返回详细原因", now)
		}
	}
}
func Receipt(db *gorm.DB, no, raw string, now int64) error {
	parts := strings.Split(raw, ";")
	if len(parts) != 3 || parts[0] != "T_event" || no == "" {
		return Invalid
	}
	ts := Number(parts[1])
	v := strings.Split(parts[2], ",")
	if ts == 0 || ts > now+60 || len(v) != 4 || !cmdPattern.MatchString(v[0]) {
		return Invalid
	}
	ok, known := map[string]string{"SUCCESS": "1", "ACCEPTED": "1", "FAILED": "0", "REJECTED": "0", "BUSY": "0"}[v[3]]
	if !known || ok != v[1] {
		return Invalid
	}
	return db.Transaction(func(tx *gorm.DB) error {
		t, e := TargetOne(Lock(tx), no)
		if e != nil {
			return e
		}
		var d Detail
		if e = Lock(tx).Where("device_no=? AND command=? AND attempts>0", no, v[0]).Take(&d).Error; e != nil {
			return e
		}
		if d.Command != v[0] || ts < Number(v[0][:10])-60 || d.DeviceID != t.DeviceID || d.Epoch != t.Epoch || d.Company != t.Company && !d.Recovery || d.Recovery && t.Company != 0 {
			return Denied
		}
		if d.Active && d.Expires <= now {
			d.Stop("EXPIRED", "下发任务已过期", now)
		}
		if d.Active && !d.Matches(t) {
			d.Stop("SKIPPED", "配置或归属已变更", now)
		}
		if !d.Active && d.Dispatch != "CANCELLED" && d.Dispatch != "EXPIRED" && d.Dispatch != "SKIPPED" {
			return nil
		}
		if v[3] == "SUCCESS" {
			// Do not let a delayed result overwrite or contradict later trusted evidence.
			if (ts < t.Observed || d.ID < t.LastDetail) && (t.ActualID != d.CoverID || t.ActualVersion != d.Version) {
				if !d.Active {
					return tx.Save(&d).Error
				}
				return nil
			}
			if e = confirm(tx, t, d.CoverID, d.Version, ts, d.ID, now); e != nil {
				return e
			}
		}
		received(&d, v[3], now)
		return tx.Save(&d).Error
	})
}

// Heartbeat is called only after a live heartbeat was accepted. Double zero
// cannot establish a factory reset without an explicit recovery receipt.
func Heartbeat(db *gorm.DB, no string, ts, now int64, fields []string) error {
	if len(fields) < 57 || ts <= 0 || ts < now-300 || ts > now+60 {
		return Invalid
	}
	cid, ver := Number(fields[55]), Number(fields[56])
	if (cid == 0 || ver == 0) && (fields[55] != "0" || fields[56] != "0") {
		return Invalid
	}
	return db.Transaction(func(tx *gorm.DB) error {
		t, e := TargetOne(Lock(tx), no)
		if e != nil {
			return e
		}
		if ts < t.Observed {
			return nil
		}
		if cid > 0 {
			// A device may still display the previous owner's image. A recognised
			// historical pair proves a live heartbeat but must never enter this tenant's display.
			var v Version
			if e = tx.Select("id,company").Where("id=? AND cover_id=?", ver, cid).Take(&v).Error; e != nil {
				return e
			}
			if v.Company != t.Company {
				cid, ver = 0, 0
			}
		}
		var d Detail
		e = Lock(tx).Where("device_id=? AND active=1", t.DeviceID).Order("id desc").Limit(1).Find(&d).Error
		if e != nil {
			return e
		}
		matching := d.ID > 0 && d.Matches(t) && d.Expires > now
		if cid > 0 && ts > t.Observed {
			detail := int64(0)
			if matching && cid == d.CoverID && ver == d.Version && d.Sent != nil && ts >= d.issued() {
				detail = d.ID
			}
			if e = confirm(tx, t, cid, ver, ts, detail, now); e != nil {
				return e
			}
		}
		if d.ID == 0 {
			return nil
		}
		switch {
		case d.Expires <= now:
			d.Stop("EXPIRED", "下发任务已过期", now)
		case !matching:
			d.Stop("SKIPPED", "配置或归属已变更", now)
		case cid > 0 && cid == d.CoverID && ver == d.Version && ts > t.Observed:
			if d.Sent == nil {
				d.Stop("SKIPPED", "已生效", now)
			} else if ts >= d.issued() {
				received(&d, "SUCCESS", now)
			}
		default:
			if d.WaitOnline || d.Reason == NeedFirmware {
				d.WaitOnline = false
				if d.Sent == nil {
					d.NextAt = now
				}
			}
		}
		return tx.Save(&d).Error
	})
}
