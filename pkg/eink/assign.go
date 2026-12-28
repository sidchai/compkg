package eink

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"strings"
	"time"
)

type Assignment struct {
	CoverID   string `json:"coverId"`
	DeviceNos string `json:"deviceNos"`
}
type Row struct {
	No      string `json:"deviceNo"`
	CoverID string `json:"coverId"`
	Status  string `json:"status"`
	Changed bool   `json:"changed"`
	Reason  string `json:"failReason"`
}
type Result struct {
	BindStatus string `json:"bindStatus"`
	Total      int    `json:"total"`
	Success    int    `json:"successCount"`
	Fail       int    `json:"failCount"`
	Rows       []Row  `json:"rows"`
}

func Split(s string) ([]string, error) {
	if strings.ContainsAny(s, "，;；\r\n\x00") {
		return nil, Problem("设备号请使用英文逗号分隔")
	}
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			if len(v) > 64 {
				return nil, Invalid
			}
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil, Problem("设备号不能为空")
	}
	return out, nil
}
func BindStatus(ok, fail int) string {
	if ok == 0 && fail == 0 {
		return "NOT_REQUESTED"
	}
	if ok == 0 {
		return "FAILED"
	}
	if fail > 0 {
		return "PARTIAL_FAILED"
	}
	return "SUCCESS"
}
func Assign(db *gorm.DB, a Actor, key string, items []Assignment) (Result, error) {
	var nos []string
	ids := map[string]string{}
	if len(items) < 1 || len(items) > 200 {
		return Result{}, Invalid
	}
	for _, item := range items {
		if strings.TrimSpace(item.CoverID) == "" {
			return Result{}, Invalid
		}
		ns, e := Split(item.DeviceNos)
		if e != nil {
			return Result{}, e
		}
		for _, no := range ns {
			if id, ok := ids[no]; !ok {
				ids[no] = item.CoverID
				nos = append(nos, no)
			} else if id != item.CoverID {
				ids[no] = ""
			}
		}
	}
	if len(nos) > 1000 {
		return Result{}, Problem("单次请求最多关联1000台设备")
	}
	return Once(db, a, "assign", key, items, func(tx *gorm.DB) (Result, error) {
		out := Result{Total: len(nos)}
		targets, e := LoadForBinding(tx, a.Company, nos, true)
		if e != nil {
			return out, e
		}
		var covers []Cover
		if e = Available(tx, a.Company).Find(&covers).Error; e != nil {
			return out, e
		}
		ok := map[string]bool{}
		for _, c := range covers {
			ok[ID(c.ID)] = true
		}
		for _, no := range nos {
			r := Row{No: no, CoverID: ids[no], Status: "FAILED"}
			t := targets[no]
			switch {
			case r.CoverID == "":
				r.Reason = "同一设备对应多个封面"
			case !ok[r.CoverID]:
				r.Reason = "封面不存在或不可用"
			case t.DeviceID == 0:
				r.Reason = string(Denied)
			case t.Model != Model:
				r.Reason = string(Unsupported)
			default:
				r.Changed = t.Specified != Number(r.CoverID)
				if r.Reason, e = BindItem(tx, a, t, Number(r.CoverID)); e != nil {
					return out, e
				}
				if r.Reason == "" {
					r.Status = "SUCCESS"
					out.Success++
				} else {
					r.Changed = false
				}
			}
			out.Rows = append(out.Rows, r)
		}
		out.Fail = out.Total - out.Success
		out.BindStatus = BindStatus(out.Success, out.Fail)
		return out, nil
	})
}
func LoadForBinding(tx *gorm.DB, company int64, nos []string, lock bool) (map[string]Target, error) {
	result := map[string]Target{}
	for len(nos) > 0 {
		n := min(500, len(nos))
		var rows []struct{ No string }
		db := tx.Table("device").Select("device_no AS no").Where("status=0 AND account_id=? AND device_no IN ?", company, nos[:n]).Order("id")
		if lock {
			db = Lock(db)
		}
		if e := db.Find(&rows).Error; e != nil {
			return nil, e
		}
		for _, d := range rows {
			result[d.No] = Target{DeviceID: -1, DeviceNo: d.No}
		}
		source := tx
		if lock {
			source = Lock(tx)
		}
		targets, e := Lookup(source, company, nos[:n])
		if e != nil {
			return nil, e
		}
		for no, t := range targets {
			result[no] = t
		}
		nos = nos[n:]
	}
	return result, nil
}
func SetBinding(tx *gorm.DB, a Actor, t Target, id int64) error {
	if t.DeviceID <= 0 || t.Company != a.Company || t.Model != Model {
		return Denied
	}
	if t.Specified == id {
		return nil
	}
	b := Binding{DeviceID: t.DeviceID, Company: a.Company, Epoch: t.Epoch, CoverID: id, Revision: t.Revision + 1}
	if e := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&b).Error; e != nil {
		return e
	}
	goal := id
	if goal == 0 {
		goal = t.DefaultID
	}
	if goal != t.CoverID {
		if e := Invalidate(tx, a.Company, 0, t.DeviceID); e != nil {
			return e
		}
	}
	kind := "REBIND"
	if id == 0 {
		kind = "UNBIND"
	} else if t.Specified == 0 {
		kind = "BIND"
	}
	before, after := "跟随企业默认", "跟随企业默认"
	if t.Specified > 0 {
		c, e := Get(tx, a.Company, t.Specified)
		if e != nil {
			return e
		}
		before = c.Name
	}
	if id > 0 {
		c, e := Get(tx, a.Company, id)
		if e != nil {
			return e
		}
		after = c.Name
	}
	for _, cid := range []int64{t.Specified, id} {
		if cid > 0 {
			if e := Log(tx, a, cid, kind, before, after, t.DeviceNo, 1); e != nil {
				return e
			}
		}
	}
	return nil
}

type DefaultPlan struct {
	Previous    string `json:"previous"`
	Name        string `json:"coverName"`
	Follow      int    `json:"following"`
	Specified   int    `json:"specified"`
	Changed     int    `json:"changed"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

func PlanDefault(tx *gorm.DB, a Actor, id int64, all bool, confirm string) (plan DefaultPlan, err error) {
	if id == 0 && all {
		return plan, Invalid
	}
	prior, e := Default(tx, a.Company)
	if e != nil {
		return plan, e
	}
	if prior > 0 {
		v, e := Get(tx, a.Company, prior)
		if e != nil {
			return plan, e
		}
		plan.Previous = v.Name
	}
	var next Cover
	if id > 0 {
		next, e = Get(tx, a.Company, id)
		if e != nil {
			return plan, e
		}
		plan.Name = next.Name
	}
	var list []Target
	q := Targets(tx).Where("d.account_id=?", a.Company).Order("d.id")
	if confirm != "" {
		q = Lock(q)
	}
	if e = q.Find(&list).Error; e != nil {
		return plan, e
	}
	keys := make([]string, len(list))
	for i, t := range list {
		keys[i] = t.Key()
		if t.Specified > 0 {
			plan.Specified++
		} else {
			plan.Follow++
		}
		if (all || t.Specified == 0) && t.CoverID != id {
			plan.Changed++
		}
	}
	plan.Fingerprint = Digest([]any{a, prior, plan.Previous, next.ID, next.Name, next.Version, all, keys})
	if confirm == "" {
		return plan, nil
	}
	if confirm != plan.Fingerprint {
		return plan, Changed
	}
	if prior != id {
		if e = tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&Preference{Company: a.Company, CoverID: id}).Error; e != nil {
			return plan, e
		}
		for _, cid := range []int64{prior, id} {
			if cid > 0 {
				k := "SET_DEFAULT"
				if cid == prior {
					k = "CLEAR_DEFAULT"
				}
				if e = Log(tx, a, cid, k, plan.Previous, plan.Name, "", plan.Changed); e != nil {
					return plan, e
				}
			}
		}
	}
	for _, t := range list {
		if all && t.Specified > 0 {
			t.DefaultID = id
			if e = SetBinding(tx, a, t, 0); e != nil {
				return plan, e
			}
		} else if t.Specified == 0 && t.CoverID != id {
			if e = Invalidate(tx, a.Company, 0, t.DeviceID); e != nil {
				return plan, e
			}
		}
	}
	return plan, nil
}

// A change to the effective version invalidates only unfinished rows.
func Invalidate(tx *gorm.DB, company, cover, device int64) error {
	q := tx.Model(&Detail{}).Where("company=? AND active=1", company)
	if device > 0 {
		q = q.Where("device_id=?", device)
	} else {
		q = q.Where("cover_id=?", cover)
	}
	return q.Updates(map[string]any{"dispatch": "SKIPPED", "reason": "配置或归属已变更", "active": false, "apply": nil, "finished": time.Now().Unix()}).Error
}

// BindItem is used for batch operations with a per-device result. Changing
// the company default remains one all-or-nothing transaction.
func BindItem(tx *gorm.DB, a Actor, t Target, id int64) (string, error) {
	if t.Specified == id {
		return "", nil
	}
	kind := "REBIND"
	if id == 0 {
		kind = "UNBIND"
	} else if t.Specified == 0 {
		kind = "BIND"
	}
	return batchItem(tx, a, []int64{t.Specified, id}, kind, t.Name, "", t.DeviceNo, func(item *gorm.DB) error {
		return SetBinding(item, a, t, id)
	})
}
