// Package eink is the Gen4 SG601 cover store and event-22 state machine.
// Callers supply an authenticated company scope and a primary database handle.
package eink

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"strconv"
	"strings"
	"time"
)

const (
	Immediate = "IMMEDIATE"
	Idle      = "IDLE"
	Model     = "SG601"
)

type Problem string

func (e Problem) Error() string { return string(e) }

const (
	Invalid     Problem = "参数不合法"
	Missing     Problem = "资源不存在或无权操作"
	Changed     Problem = "数据已变化，请重新预检"
	Conflict    Problem = "requestId 已用于其他请求"
	Denied      Problem = "设备不存在或无权操作"
	Unsupported Problem = "设备不支持墨水屏"
)

func Message(err error) string {
	var p Problem
	if errors.As(err, &p) {
		return string(p)
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return string(Missing)
	}
	return "墨水屏服务处理失败，请稍后重试"
}

type Actor struct {
	Company int64
	User    string
	Origin  string
}
type Cover struct {
	ID        int64  `json:"coverId,string"`
	Company   int64  `json:"accountId"`
	Name      string `json:"coverName"`
	Strategy  string `json:"updateStrategy"`
	Version   int64  `json:"-"`
	Uploader  string `json:"uploader"`
	Created   int64  `json:"createdAt"`
	Updated   int64  `json:"updatedAt"`
	Deleted   int64  `json:"deletedAt"`
	DeletedBy string `json:"deletedBy"`
}
type Version struct {
	ID                 int64
	Company, CoverID   int64
	FileName, Original string
	CRC                uint32
	Content            []byte `gorm:"type:mediumblob"`
}
type Preference struct {
	Company int64 `gorm:"primaryKey;autoIncrement:false"`
	CoverID int64
}
type Binding struct {
	DeviceID                          int64 `gorm:"primaryKey;autoIncrement:false"`
	Company, Epoch, CoverID, Revision int64
}
type Display struct {
	DeviceID                                                          int64 `gorm:"primaryKey;autoIncrement:false"`
	Company, Epoch, CoverID, Version, Confirmed, Observed, LastDetail int64
	Trusted                                                           bool
}
type Audit struct {
	ID       int64  `json:"-"`
	Company  int64  `json:"accountId"`
	CoverID  int64  `json:"-"`
	Kind     string `json:"type"`
	Operator string `json:"operator"`
	Origin   string `json:"origin"`
	Before   string `json:"before"`
	After    string `json:"after"`
	DeviceNo string `json:"deviceNo"`
	Count    int    `json:"count"`
	Reason   string `json:"failReason"`
	Created  int64  `json:"createdAt"`
}
type Replay struct {
	ID     string
	Digest string
	Result string `gorm:"type:longtext"`
}

func (Cover) TableName() string      { return "eink_cover" }
func (Version) TableName() string    { return "eink_version" }
func (Preference) TableName() string { return "eink_preference" }
func (Binding) TableName() string    { return "eink_binding" }
func (Display) TableName() string    { return "eink_display" }
func (Audit) TableName() string      { return "eink_audit" }
func (Replay) TableName() string     { return "eink_replay" }

func ID(n int64) string {
	if n <= 0 {
		return ""
	}
	return strconv.FormatInt(n, 10)
}
func Number(v string) int64 {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 || ID(n) != v {
		return 0
	}
	return n
}
func Token() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
func Digest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func Strategy(s string) string {
	if s == Idle {
		return Idle
	}
	return Immediate
}
func Lock(db *gorm.DB) *gorm.DB { return db.Clauses(clause.Locking{Strength: "UPDATE"}) }

// All configuration changes and task creation in a tenant use the same lock.
// An empty tenant is reserved for recovery and cannot be selected via HTTP.
func LockCompany(db *gorm.DB, company int64) error {
	if company <= 0 {
		return Missing
	}
	var row struct{ ID int64 }
	return Lock(db).Table("account").Select("id").Where("id=? AND status=0 AND parent_id=0 AND account_type IN (2,5)", company).Take(&row).Error
}
func Atomic(db *gorm.DB, a Actor, fn func(*gorm.DB) error) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := LockCompany(tx, a.Company); err != nil {
			return err
		}
		return fn(tx)
	})
}
func Once[T any](db *gorm.DB, a Actor, op, key string, in any, fn func(*gorm.DB) (T, error)) (out T, err error) {
	if len(key) > 128 || key != "" && strings.TrimSpace(key) == "" {
		return out, Invalid
	}
	err = Atomic(db, a, func(tx *gorm.DB) error {
		r := Replay{ID: Digest([]any{a.Company, op, key}), Digest: Digest(in)}
		if key != "" {
			var old Replay
			e := tx.Where("id=?", r.ID).Limit(1).Find(&old).Error
			if e == nil && old.ID != "" {
				if old.Digest != r.Digest {
					return Conflict
				}
				return json.Unmarshal([]byte(old.Result), &out)
			}
			if e != nil {
				return e
			}
		}
		value, e := fn(tx)
		if e != nil {
			return e
		}
		out = value
		if key == "" {
			return nil
		}
		b, e := json.Marshal(out)
		if e != nil {
			return e
		}
		r.Result = string(b)
		return tx.Create(&r).Error
	})
	return
}
func Log(tx *gorm.DB, a Actor, id int64, kind, before, after, no string, count int) error {
	return tx.Create(&Audit{Company: a.Company, CoverID: id, Operator: a.User, Origin: a.Origin, Kind: kind, Before: before, After: after, DeviceNo: no, Count: count, Created: time.Now().Unix()}).Error
}
func Available(db *gorm.DB, company int64) *gorm.DB {
	return db.Model(&Cover{}).Where("company=? AND deleted=0 AND version>0", company)
}
func Get(db *gorm.DB, company, id int64) (v Cover, err error) {
	err = Available(db, company).Where("id=?", id).Take(&v).Error
	return
}
func Default(db *gorm.DB, company int64) (id int64, err error) {
	var pref Preference
	err = db.Where("company=?", company).Limit(1).Find(&pref).Error
	return pref.CoverID, err
}

type Target struct {
	DeviceID, Company, Epoch                                  int64
	DeviceNo, Model, Firmware                                 string
	Online, Recording                                         int
	GroupID, Specified, Revision, DefaultID, CoverID, Version int64
	Name, Strategy                                            string
	ActualID, ActualVersion, Confirmed, Observed, LastDetail  int64
	ActualName                                                string
	Trusted                                                   bool
}

func (t Target) Applied() bool {
	return t.Trusted && t.ActualID == t.CoverID && t.ActualVersion == t.Version
}
func (t Target) Source() string {
	if t.Specified > 0 {
		return "DEVICE"
	}
	if t.DefaultID > 0 {
		return "DEFAULT"
	}
	return "FACTORY"
}
func (t Target) Actual() string {
	if !t.Trusted {
		return ""
	}
	if t.ActualID == 0 {
		return "出厂封面"
	}
	return t.ActualName
}
func (t Target) Title() string {
	if t.CoverID == 0 {
		return "出厂封面"
	}
	return t.Name
}
func (t Target) Key() string {
	return Digest([]any{t.DeviceID, t.Company, t.Epoch, t.DeviceNo, t.Specified, t.Revision, t.CoverID, t.Version})
}

const pendingExpr = "(es.trusted IS NULL OR es.trusted=0 OR es.cover_id<>COALESCE(ec.id,0) OR es.version<>COALESCE(ec.version,0))"

func JoinTarget(db *gorm.DB) *gorm.DB {
	return db.Joins("LEFT JOIN eink_binding eb ON eb.device_id=d.id AND eb.company=d.account_id AND eb.epoch=d.command_epoch").
		Joins("LEFT JOIN eink_preference ep ON ep.company=d.account_id").
		Joins("LEFT JOIN eink_cover ec ON ec.company=d.account_id AND ec.id=COALESCE(NULLIF(eb.cover_id,0),ep.cover_id) AND ec.deleted=0 AND ec.version>0").
		Joins("LEFT JOIN eink_display es ON es.device_id=d.id AND es.company=d.account_id AND es.epoch=d.command_epoch")
}
func FilterPending(db *gorm.DB, pending bool) *gorm.DB {
	if pending {
		return db.Where(pendingExpr)
	}
	return db.Where("NOT " + pendingExpr)
}

// FilterModel matches the effective SG601 model after joining active settings as ds.
// Compare each column separately: combining different MySQL collations in COALESCE
// can fail with error 1267 even when there is no matching settings row.
func FilterModel(db *gorm.DB) *gorm.DB {
	return db.Where("(ds.device_new_type=? OR (NULLIF(ds.device_new_type,'') IS NULL AND d.device_type=?))", Model, Model)
}

func Targets(db *gorm.DB) *gorm.DB {
	devices := db.Table("device d").Joins("LEFT JOIN device_setting ds ON ds.device_no=d.device_no AND ds.status=0").Where("d.status=0")
	return JoinTarget(FilterModel(devices)).
		Joins("LEFT JOIN eink_cover ea ON ea.company=d.account_id AND ea.id=es.cover_id").
		Select(`d.id device_id,d.account_id company,d.command_epoch epoch,d.device_no,d.device_version firmware, 'SG601' model,d.online_status online,d.record_status recording,d.device_group_id group_id,
 COALESCE(eb.cover_id,0) specified,COALESCE(eb.revision,0) revision,COALESCE(ep.cover_id,0) default_id,COALESCE(ec.id,0) cover_id,COALESCE(ec.version,0) version,
 ec.name,COALESCE(NULLIF(ec.strategy,''),'IMMEDIATE') strategy,es.cover_id actual_id,es.version actual_version,es.confirmed,es.observed,es.last_detail,es.trusted,ea.name actual_name`)
}
func Lookup(db *gorm.DB, company int64, nos []string) (map[string]Target, error) {
	out := map[string]Target{}
	for len(nos) > 0 {
		n := min(500, len(nos))
		var list []Target
		if e := Targets(db).Where("d.account_id=? AND d.device_no IN ?", company, nos[:n]).Scan(&list).Error; e != nil {
			return nil, e
		}
		for _, t := range list {
			out[t.DeviceNo] = t
		}
		nos = nos[n:]
	}
	return out, nil
}
func TargetOne(db *gorm.DB, no string) (t Target, err error) {
	err = Targets(db).Where("d.device_no=?", no).Limit(1).Scan(&t).Error
	if err == nil && (t.DeviceID == 0 || t.DeviceNo != no) {
		err = Denied
	}
	return
}
func Page(total int64, page, size int, rows any) map[string]any {
	return map[string]any{"pageNum": page, "total": total, "pages": (total + int64(size) - 1) / int64(size), "rows": rows}
}
func PageOK(page, size int) bool { return page > 0 && page <= 100000000 && size > 0 && size <= 100 }

// batchItem isolates the writes for one previously authorised item. Unknown
// database failures abort the batch, since its outer transaction may be lost.
func batchItem(tx *gorm.DB, a Actor, ids []int64, kind, before, after, no string, run func(*gorm.DB) error) (string, error) {
	err := tx.Transaction(run)
	if err == nil {
		return "", nil
	}
	var problem Problem
	if !errors.As(err, &problem) && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	reason := Message(err)
	for _, id := range ids {
		if id == 0 {
			continue
		}
		audit := Audit{Company: a.Company, CoverID: id, Kind: kind, Operator: a.User, Origin: a.Origin, Before: before, After: after, DeviceNo: no, Reason: reason, Created: time.Now().Unix()}
		if err := tx.Create(&audit).Error; err != nil {
			return "", err
		}
	}
	return reason, nil
}
