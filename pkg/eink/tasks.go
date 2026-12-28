package eink

import (
	"gorm.io/gorm"
	"sort"
	"strings"
	"time"
)

type Job struct {
	ID          string `json:"dispatchTaskId"`
	Company     int64  `json:"accountId"`
	CompanyName string `gorm:"->;-:migration" json:"companyName"`
	Kind        string `json:"type"`
	Creator     string `json:"creator"`
	Parent      string `json:"parent"`
	Origin      string `json:"origin"`
	Created     int64  `json:"createdAt"`
	Expires     int64  `json:"expiresAt"`
}
type Detail struct {
	ID                        int64   `json:"-"`
	JobID                     string  `json:"-"`
	Company                   int64   `json:"-"`
	DeviceID                  int64   `json:"-"`
	DeviceNo                  string  `json:"deviceNo"`
	Epoch                     int64   `json:"-"`
	CoverID                   int64   `json:"coverId,string"`
	Version                   int64   `json:"-"`
	Name                      string  `json:"coverName"`
	Strategy                  string  `json:"updateStrategy"`
	FileName                  string  `json:"-"`
	CRC                       uint32  `json:"-"`
	Command                   string  `json:"-"`
	Dispatch                  string  `json:"dispatchStatus"`
	Apply                     *string `json:"applyStatus"`
	Sent                      *int64  `json:"sentAt"`
	Accepted                  *int64  `json:"acceptedAt"`
	Applied                   *int64  `json:"appliedAt"`
	Attempts                  int     `json:"attempts"`
	Reason                    string  `json:"reason"`
	Active                    bool    `json:"-"`
	Recovery                  bool    `json:"-"`
	WaitOnline                bool    `json:"-"`
	NextAt, Expires, Finished int64   `json:"-"`
}

func (Job) TableName() string    { return "eink_job" }
func (Detail) TableName() string { return "eink_detail" }
func ptr[T any](v T) *T          { return &v }
func (d Detail) Matches(t Target) bool {
	if t.DeviceID != d.DeviceID || t.Epoch != d.Epoch || t.DeviceNo != d.DeviceNo {
		return false
	}
	if d.Recovery {
		return t.Company == 0 && d.CoverID == 0
	}
	return d.Company == t.Company && d.CoverID == t.CoverID && d.Version == t.Version
}
func (d *Detail) Stop(state, reason string, now int64) {
	d.Active = false
	d.Dispatch = state
	if d.Accepted != nil && (state == "CANCELLED" || state == "EXPIRED") {
		reason += "，设备已收到，仍可能执行"
	}
	d.Reason = reason
	d.Finished = now
	if state != "ACCEPTED" {
		d.Apply = nil
	}
}

func (d Detail) skippedSnapshot(now int64) Detail {
	return Detail{Company: d.Company, DeviceID: d.DeviceID, DeviceNo: d.DeviceNo, Epoch: d.Epoch, CoverID: d.CoverID, Version: d.Version, Name: d.Name, Strategy: d.Strategy, FileName: d.FileName, CRC: d.CRC, Recovery: d.Recovery, Expires: now + 7*86400}
}

type Stats struct {
	Status   string `json:"status"`
	Selected int    `json:"selected"`
	Total    int    `json:"total"`
	Skipped  int    `json:"skipped"`
	Signed   int    `json:"signed"`
	Applied  int    `json:"applied"`
	Failed   int    `json:"failed"`
}
type GroupSummary struct {
	ID    int64  `json:"groupId"`
	Name  string `json:"name"`
	Count int    `json:"count"`
}
type Plan struct {
	Groups []GroupSummary `json:"groups,omitempty"`
	JobID  string         `json:"dispatchTaskId"`
	Stats
	Already     int    `json:"alreadyApplied"`
	Duplicate   int    `json:"duplicate"`
	Changed     int    `json:"changed"`
	Online      int    `json:"online"`
	Offline     int    `json:"offline"`
	Fingerprint string `json:"fingerprint,omitempty"`
}
type Selection struct {
	Covers []string `json:"coverIds"`
	Nos    string   `json:"deviceNos"`
	Groups []int64  `json:"groupIds"`
}

func (s Selection) Validate(api bool) error {
	count := 0
	if len(s.Covers) > 0 {
		count++
	}
	if len(s.Groups) > 0 {
		if api {
			return Invalid
		}
		count++
	}
	if s.Nos != "" {
		count++
	}
	if count != 1 || len(s.Covers) > 1000 || len(s.Groups) > 1000 {
		return Invalid
	}
	return nil
}
func SelectTargets(tx *gorm.DB, a Actor, s Selection, subset string, lock bool) ([]Target, error) {
	if e := s.Validate(false); e != nil {
		return nil, e
	}
	q := Targets(tx).Where("d.account_id=?", a.Company)
	var req map[string]bool
	var requested []string
	if len(s.Covers) > 0 {
		ids := map[int64]bool{}
		var list []int64
		for _, v := range s.Covers {
			n := Number(v)
			if n == 0 && v != "0" {
				return nil, Invalid
			}
			if !ids[n] {
				ids[n] = true
				list = append(list, n)
			}
		}
		var total int64
		if e := Available(tx, a.Company).Where("id IN ?", list).Count(&total).Error; e != nil {
			return nil, e
		}
		if ids[0] {
			total++
		}
		if int(total) != len(list) {
			return nil, Missing
		}
		q = q.Where("COALESCE(ec.id,0) IN ?", list)
	}
	if len(s.Groups) > 0 {
		ids := map[int64]bool{}
		for _, id := range s.Groups {
			if id <= 0 {
				return nil, Invalid
			}
			ids[id] = true
		}
		var found []int64
		groups := tx.Table("device_group")
		if lock {
			groups = Lock(groups)
		}
		if e := groups.Where("status=0 AND account_id=? AND id IN ?", a.Company, s.Groups).Pluck("id", &found).Error; e != nil {
			return nil, e
		}
		if len(found) != len(ids) {
			return nil, Missing
		}
		q = q.Where("d.device_group_id IN ?", s.Groups)
	}
	if subset != "" {
		if len(s.Covers) != 1 {
			return nil, Invalid
		}
		s.Nos = subset
	}
	if s.Nos != "" {
		ns, e := Split(s.Nos)
		if e != nil {
			return nil, e
		}
		req = map[string]bool{}
		for _, no := range ns {
			if !req[no] {
				requested = append(requested, no)
			}
			req[no] = true
		}
		if len(requested) > 10000 {
			return nil, Problem("一次最多提交10000个设备号")
		}
		q = q.Where("d.device_no IN ?", requested)
	}
	if lock {
		q = Lock(q)
	}
	var list []Target
	if e := q.Order("d.id").Find(&list).Error; e != nil {
		return nil, e
	}
	if req != nil {
		for _, t := range list {
			if !req[t.DeviceNo] {
				return nil, Denied
			}
			delete(req, t.DeviceNo)
		}
		if len(req) > 0 {
			// Only echo user-supplied identifiers, never the owner or model.
			var invalid []string
			for _, no := range requested {
				if req[no] {
					invalid = append(invalid, no)
				}
			}
			return nil, Problem("请移除范围外设备：" + strings.Join(invalid, ","))
		}
	}
	return list, nil
}
func Expire(tx *gorm.DB, company, now int64) error {
	q := tx.Model(&Detail{}).Where("active=1 AND expires<=?", now)
	if company != 0 {
		q = q.Where("company=?", company)
	}
	return terminate(q, "EXPIRED", "下发任务已过期", now)
}
func terminate(q *gorm.DB, state, reason string, now int64) error {
	notice := gorm.Expr("CASE WHEN accepted IS NULL THEN ? ELSE ? END", reason, reason+"，设备已收到，仍可能执行")
	return q.Updates(map[string]any{"dispatch": state, "reason": notice, "active": false, "apply": nil, "finished": now}).Error
}
func Cancel(tx *gorm.DB, company int64, id string, system bool) error {
	j, e := GetJob(tx, company, id, system)
	if e != nil {
		return e
	}
	now := time.Now().Unix()
	if j.Expires <= now {
		return terminate(tx.Model(&Detail{}).Where("job_id=? AND active=1", j.ID), "EXPIRED", "下发任务已过期", now)
	}
	return terminate(tx.Model(&Detail{}).Where("job_id=? AND active=1", j.ID), "CANCELLED", "下发任务已取消", now)
}

const JobColumns = "eink_job.*, (SELECT ac.company FROM account ac WHERE ac.id=eink_job.company) AS company_name"

func GetJob(tx *gorm.DB, company int64, id string, system bool) (j Job, e error) {
	q := tx.Where("company=? AND id=?", company, id)
	if !system {
		q = q.Where("kind<>?", "RECOVERY")
	}
	e = q.Select(JobColumns).Take(&j).Error
	return
}

// PlanJob is side-effect free in preview mode. Commit callers hold the company
// lock, re-run selection and compare the entire plan, including skipped rows.
func PlanJob(tx *gorm.DB, a Actor, kind, parent string, list []Target, prior map[string]Detail, confirm string, commit bool, groups ...GroupSummary) (p Plan, err error) {
	now := time.Now().Unix()
	if kind == "SINGLE" && prior == nil && (len(list) != 1 || list[0].Online != 1) {
		return p, Problem("设备离线，无法刷新封面")
	}
	if kind == "" || len(list) == 0 && len(prior) == 0 {
		return p, Problem("没有可执行的设备")
	}
	if commit {
		if err = Expire(tx, a.Company, now); err != nil {
			return
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].DeviceID < list[j].DeviceID })
	var active []Detail
	if err = tx.Where("company=? AND active=1 AND expires>?", a.Company, now).Find(&active).Error; err != nil {
		return
	}
	old := map[int64]Detail{}
	for _, d := range active {
		old[d.DeviceID] = d
	}
	var versions []Version
	if err = tx.Table("eink_version v").Select("v.id,v.cover_id,v.file_name,v.crc").Joins("JOIN eink_cover c ON c.version=v.id AND c.id=v.cover_id AND c.company=v.company").Where("v.company=? AND c.deleted=0", a.Company).Scan(&versions).Error; err != nil {
		return
	}
	files := map[int64]Version{}
	for _, v := range versions {
		files[v.ID] = v
	}
	p.Groups = groups
	keys := []any{a, kind, parent, groups}
	details := make([]Detail, 0, len(list))
	seen := map[string]bool{}
	for _, t := range list {
		if seen[t.DeviceNo] {
			continue
		}
		seen[t.DeviceNo] = true
		if t.Model != Model || t.Company != a.Company && !(kind == "RECOVERY" && t.Company == 0) {
			return p, Denied
		}
		v := files[t.Version]
		if t.CoverID > 0 && (v.ID == 0 || v.CoverID != t.CoverID) {
			return p, Changed
		}
		d := Detail{Company: a.Company, DeviceID: t.DeviceID, DeviceNo: t.DeviceNo, Epoch: t.Epoch, CoverID: t.CoverID, Version: t.Version, Name: t.Title(), Strategy: Strategy(t.Strategy), CRC: v.CRC, FileName: v.FileName, Active: true, Recovery: kind == "RECOVERY", Dispatch: "PENDING", Apply: ptr("PENDING"), WaitOnline: t.Online != 1, Expires: now + 7*86400, NextAt: now}
		if d.CoverID == 0 {
			d.Reason = NoFactoryProtocol
		}
		prev, exists := old[t.DeviceID]
		switch {
		case prior != nil && !prior[t.DeviceNo].Matches(t):
			// A skipped row cannot become a bridge to a new target on the next filtered send.
			original, ok := prior[t.DeviceNo]
			if !ok {
				return p, Changed
			}
			d = original.skippedSnapshot(now)
			p.Changed++
			d.Stop("SKIPPED", "配置或归属已变更", now)
		case t.Applied() && !d.Recovery:
			p.Already++
			d.Stop("SKIPPED", "已生效", now)
		case exists && prev.Matches(t):
			p.Duplicate++
			d.Stop("SKIPPED", "已有相同任务", now)
		default:
			if exists && commit {
				if err = Invalidate(tx, a.Company, 0, t.DeviceID); err != nil {
					return
				}
			}
			if d.WaitOnline {
				p.Offline++
			} else {
				p.Online++
			}
		}
		keys = append(keys, []any{t.Key(), t.Name, t.GroupID, t.Online, d.Strategy, d.Reason, prev.ID})
		details = append(details, d)
	}
	if prior != nil {
		var missing []string
		for no := range prior {
			if !seen[no] {
				missing = append(missing, no)
			}
		}
		sort.Strings(missing)
		for _, no := range missing {
			r := prior[no]
			d := r.skippedSnapshot(now)
			d.Stop("SKIPPED", "配置或归属已变更", now)
			p.Changed++
			details = append(details, d)
			keys = append(keys, no)
		}
	}
	p.Selected = len(details)
	p.Skipped = p.Already + p.Duplicate + p.Changed
	p.Total = p.Selected - p.Skipped
	p.Status = "PENDING"
	if p.Total == 0 {
		p.Status = "SKIPPED"
	}
	p.Fingerprint = Digest(keys)
	if !commit {
		return p, nil
	}
	if confirm != "" && confirm != p.Fingerprint {
		return p, Changed
	}
	p.Fingerprint = ""
	if p.Total == 0 {
		return p, nil
	}
	job := Job{ID: "EP" + Token(), Company: a.Company, Kind: kind, Creator: a.User, Parent: parent, Origin: a.Origin, Created: now, Expires: now + 7*86400}
	if err = tx.Create(&job).Error; err != nil {
		return
	}
	for i := range details {
		details[i].JobID = job.ID
	}
	p.JobID = job.ID
	err = tx.CreateInBatches(details, 200).Error
	return
}
func DispatchAPI(db *gorm.DB, a Actor, key string, s Selection) (Plan, error) {
	if strings.TrimSpace(key) == "" || s.Validate(true) != nil {
		return Plan{}, Invalid
	}
	for _, id := range s.Covers {
		if Number(id) == 0 {
			return Plan{}, Invalid
		}
	}
	return Once(db, a, "dispatch", key, s, func(tx *gorm.DB) (Plan, error) {
		list, e := SelectTargets(tx, a, s, "", true)
		if e != nil {
			return Plan{}, e
		}
		return PlanJob(tx, a, "API", "", list, nil, "", true)
	})
}
func Summary(tx *gorm.DB, id string) (Stats, error) {
	var s Stats
	var counts []struct {
		Dispatch, Apply   string
		N, Receipts, Sent int
	}
	e := tx.Model(&Detail{}).Where("job_id=?", id).Select("dispatch,apply,count(*) n,count(accepted) receipts,count(sent) sent").Group("dispatch,apply").Scan(&counts).Error
	if e != nil {
		return s, e
	}
	var cancelled, expired, started bool
	for _, v := range counts {
		s.Selected += v.N
		if v.Dispatch == "SKIPPED" || v.Dispatch == "INVALID" {
			s.Skipped += v.N
			continue
		}
		s.Total += v.N
		s.Signed += v.Receipts
		if v.Sent > 0 {
			started = true
		}
		if v.Dispatch == "FAILED" || v.Apply == "FAILED" {
			s.Failed += v.N
		}
		if v.Apply == "SUCCESS" {
			s.Applied += v.N
		}
		cancelled = cancelled || v.Dispatch == "CANCELLED"
		expired = expired || v.Dispatch == "EXPIRED"
	}
	switch {
	case cancelled:
		s.Status = "CANCELLED"
	case expired:
		s.Status = "EXPIRED"
	case s.Applied == s.Total:
		s.Status = "COMPLETED"
	case s.Failed == s.Total:
		s.Status = "FAILED"
	case s.Failed+s.Applied == s.Total:
		s.Status = "PARTIAL_FAILED"
	case started || s.Failed > 0:
		s.Status = "RUNNING"
	default:
		s.Status = "PENDING"
	}
	return s, nil
}

type DetailFilter struct {
	DeviceNo        string `json:"deviceNo"`
	PartialDeviceNo bool   `json:"-"`
	Dispatch        string `json:"dispatchStatus"`
	Apply           string `json:"applyStatus"`
	SentFrom        int64  `json:"sentFrom"`
	SentTo          int64  `json:"sentTo"`
	AppliedFrom     int64  `json:"appliedFrom"`
	AppliedTo       int64  `json:"appliedTo"`
}

// Admin drawers use literal substring search. The public API keeps exact lookup.
func Contains(value string) string {
	return "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.TrimSpace(value)) + "%"
}
func Details(tx *gorm.DB, id string, f DetailFilter) (*gorm.DB, error) {
	switch f.Dispatch {
	case "", "PENDING", "SENT", "ACCEPTED", "FAILED", "SKIPPED", "CANCELLED", "EXPIRED", "INVALID":
	default:
		return nil, Invalid
	}
	switch f.Apply {
	case "", "PENDING", "SUCCESS", "FAILED":
	default:
		return nil, Invalid
	}
	if f.SentFrom < 0 || f.AppliedFrom < 0 || f.SentTo != 0 && f.SentTo < f.SentFrom || f.AppliedTo != 0 && f.AppliedTo < f.AppliedFrom {
		return nil, Invalid
	}
	q := tx.Model(&Detail{}).Where("job_id=?", id)
	if f.DeviceNo != "" {
		if f.PartialDeviceNo {
			q = q.Where("device_no LIKE ? ESCAPE '!'", Contains(f.DeviceNo))
		} else {
			q = q.Where("device_no=?", f.DeviceNo)
		}
	}
	if f.Dispatch != "" {
		q = q.Where("dispatch=?", f.Dispatch)
	}
	if f.Apply != "" {
		q = q.Where("apply=?", f.Apply)
	}
	for k, v := range map[string]int64{"sent>=?": f.SentFrom, "sent<=?": f.SentTo, "applied>=?": f.AppliedFrom, "applied<=?": f.AppliedTo} {
		if v > 0 {
			q = q.Where(k, v)
		}
	}
	return q.Order("CASE WHEN dispatch='FAILED' OR apply='FAILED' THEN 1 WHEN dispatch='SENT' THEN 2 WHEN dispatch='PENDING' THEN 3 WHEN apply='PENDING' THEN 4 WHEN apply='SUCCESS' THEN 5 ELSE 6 END,id"), nil
}

type JobResult struct {
	JobID string `json:"dispatchTaskId"`
	Stats
	Matched int64    `json:"matched"`
	Page    int      `json:"page"`
	Pages   int64    `json:"pages"`
	Rows    []Detail `json:"rows"`
}

func QueryJob(tx *gorm.DB, company int64, id string, system bool, f DetailFilter, page, size int) (v JobResult, e error) {
	if !PageOK(page, size) {
		return v, Invalid
	}
	if _, e = GetJob(tx, company, id, system); e != nil {
		return
	}
	v.JobID = id
	v.Page = page
	if v.Stats, e = Summary(tx, id); e != nil {
		return
	}
	q, e := Details(tx, id, f)
	if e != nil {
		return
	}
	if e = q.Session(&gorm.Session{}).Count(&v.Matched).Error; e != nil {
		return
	}
	v.Pages = (v.Matched + int64(size) - 1) / int64(size)
	e = q.Limit(size).Offset((page - 1) * size).Find(&v.Rows).Error
	return
}
