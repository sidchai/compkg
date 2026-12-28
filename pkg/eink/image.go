package eink

import (
	"bytes"
	"fmt"
	"gorm.io/gorm"
	"hash/crc32"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

const MaxBytes = 10 << 20
const Size = 209088
const WrongDimensions Problem = "图片尺寸不符合要求，请上传宽 528 × 高 792 像素的竖版图片。"

// Reference palette from the V4.2 interaction prototype. Replace the quantizer
// with the panel vendor's calibrated implementation when supplied.
var palette = map[byte]color.RGBA{0: {6, 6, 6, 255}, 1: {255, 255, 255, 255}, 2: {255, 220, 0, 255}, 3: {219, 33, 38, 255}, 5: {21, 74, 204, 255}, 6: {3, 129, 64, 255}}

func quantize(c color.Color) byte {
	r, g, b, a := c.RGBA()
	rr, gg, bb := int((r+65535-a)>>8), int((g+65535-a)>>8), int((b+65535-a)>>8)
	best := 1 << 30
	var id byte
	for _, k := range [...]byte{0, 1, 2, 3, 5, 6} {
		p := palette[k]
		dr, dg, db := rr-int(p.R), gg-int(p.G), bb-int(p.B)
		if dist := dr*dr + dg*dg + db*db; dist < best {
			best, id = dist, k
		}
	}
	return id
}
func offset(x, y int) (int, uint) { xn := 791 - y; return (527-x)*396 + xn/2, uint(1-xn%2) * 4 }
func Convert(raw []byte) ([]byte, error) {
	if len(raw) > MaxBytes {
		return nil, Problem("单张图片不能超过 10 MB")
	}
	cfg, kind, e := image.DecodeConfig(bytes.NewReader(raw))
	if e != nil {
		if bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")) || bytes.HasPrefix(raw, []byte{0xff, 0xd8}) {
			return nil, Problem("图片无法读取，请重新选择")
		}
		return nil, Problem("仅支持 PNG、JPG、JPEG 格式")
	}
	if kind != "png" && kind != "jpeg" {
		return nil, Problem("仅支持 PNG、JPG、JPEG 格式")
	}
	if cfg.Width != 528 || cfg.Height != 792 {
		return nil, WrongDimensions
	}
	img, _, e := image.Decode(bytes.NewReader(raw))
	if e != nil || img.Bounds() != image.Rect(0, 0, 528, 792) {
		return nil, Problem("图片无法读取，请重新选择")
	}
	buf := make([]byte, Size)
	for y := 0; y < 792; y++ {
		for x := 0; x < 528; x++ {
			i, s := offset(x, y)
			buf[i] |= quantize(img.At(x, y)) << s
		}
	}
	return buf, nil
}
func Validate(data []byte, crc uint32) error {
	if len(data) != Size || crc32.ChecksumIEEE(data) != crc {
		return Problem("BIN 长度或 CRC32 不匹配")
	}
	for _, b := range data {
		if b>>4 > 6 || b>>4 == 4 || b&15 > 6 || b&15 == 4 {
			return Problem("BIN 色号不合法")
		}
	}
	return nil
}
func Preview(v Version) ([]byte, error) {
	if e := Validate(v.Content, v.CRC); e != nil {
		return nil, e
	}
	img := image.NewRGBA(image.Rect(0, 0, 528, 792))
	for y := 0; y < 792; y++ {
		for x := 0; x < 528; x++ {
			i, s := offset(x, y)
			img.SetRGBA(x, y, palette[(v.Content[i]>>s)&15])
		}
	}
	var out bytes.Buffer
	e := png.Encode(&out, img)
	return out.Bytes(), e
}
func File(db *gorm.DB, company, id, version int64) (v Version, e error) {
	e = db.Where("id=? AND company=? AND cover_id=?", version, company, id).Take(&v).Error
	if e == nil {
		e = Validate(v.Content, v.CRC)
	}
	return
}
func BaseName(file string) string {
	s := strings.TrimSpace(file)
	if strings.ContainsAny(s, "/\\\x00\r\n") || s == "." || s == ".." {
		return ""
	}
	ext := path.Ext(s)
	switch strings.ToLower(ext) {
	case ".png", ".jpg", ".jpeg":
		s = strings.TrimSuffix(s, ext)
	}
	return strings.TrimSpace(s)
}
func ValidName(s string) bool {
	return s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= 120 && !strings.ContainsAny(s, "\r\n\x00")
}

type Naming struct {
	ID       int64  `json:"coverId,string"`
	Name     string `json:"coverName"`
	Action   string `json:"action"`
	Strategy string `json:"updateStrategy"`
	Impact   int    `json:"impact"`
	Reason   string `json:"failReason"`
	Previous int64  `json:"-"`
}

func Names(tx *gorm.DB, company int64) (map[string][]Cover, error) {
	var covers []Cover
	if e := Available(tx, company).Find(&covers).Error; e != nil {
		return nil, e
	}
	out := map[string][]Cover{}
	for _, c := range covers {
		out[c.Name] = append(out[c.Name], c)
	}
	return out, nil
}
func Allocate(used map[string][]Cover, names []string, replace, single bool, strategy string) []Naming {
	freq := map[string]int{}
	for _, s := range names {
		freq[strings.TrimSpace(s)]++
	}
	out := make([]Naming, len(names))
	for i, s := range names {
		s = strings.TrimSpace(s)
		n := Naming{Name: s, Strategy: Strategy(strategy), Action: "CREATE"}
		hits := used[s]
		switch {
		case !ValidName(s):
			n.Reason = "封面名称为空或过长"
		case replace && (freq[s] > 1 || len(hits) > 1):
			n.Reason = "存在同名封面，请先改名"
		case single && len(hits) > 0:
			n.Reason = "封面名称已存在"
		case replace && len(hits) == 1:
			n.Action = "UPDATE"
			n.ID = hits[0].ID
			n.Previous = hits[0].Version
			if strategy == "" {
				n.Strategy = Strategy(hits[0].Strategy)
			}
		default:
			for j := 1; len(used[n.Name]) > 0; j++ {
				n.Name = fmt.Sprintf("%s(%d)", s, j)
			}
			if !ValidName(n.Name) {
				n.Reason = "自动编号后名称过长"
			} else {
				used[n.Name] = []Cover{{Name: n.Name}}
			}
		}
		out[i] = n
	}
	return out
}

// Publish is called under the company lock. Versions are immutable and durable
// across nodes; the small fixed-size BLOB and pointer advance in one transaction.
func Publish(tx *gorm.DB, a Actor, n Naming, file string, data []byte) (c Cover, err error) {
	if !ValidName(n.Name) || n.Reason != "" || len(file) > 512 || n.Strategy != Idle && n.Strategy != Immediate {
		return c, Invalid
	}
	crc := crc32.ChecksumIEEE(data)
	if e := Validate(data, crc); e != nil {
		return c, e
	}
	now := time.Now().Unix()
	if n.ID == 0 {
		c = Cover{Company: a.Company, Name: n.Name, Strategy: n.Strategy, Created: now, Updated: now, Uploader: a.User}
		if err = tx.Create(&c).Error; err != nil {
			return
		}
	} else {
		if c, err = Get(tx, a.Company, n.ID); err != nil {
			return
		}
		if c.Version != n.Previous {
			return c, Changed
		}
	}
	old := c
	v := Version{Company: a.Company, CoverID: c.ID, FileName: "ei_" + Token() + ".bin", Original: file, CRC: crc, Content: data}
	if err = tx.Create(&v).Error; err != nil {
		return
	}
	c.Name, c.Strategy, c.Version, c.Updated, c.Uploader = n.Name, n.Strategy, v.ID, now, a.User
	if err = tx.Save(&c).Error; err != nil {
		return
	}
	if old.Version > 0 {
		if err = Invalidate(tx, a.Company, c.ID, 0); err != nil {
			return
		}
		if err = changeLog(tx, a, old, c); err != nil {
			return
		}
		err = Log(tx, a, c.ID, "REPLACE", old.Name, c.Name, "", n.Impact)
	} else {
		err = Log(tx, a, c.ID, "CREATE", "", c.Name, "", 0)
	}
	return
}
func changeLog(tx *gorm.DB, a Actor, old, c Cover) error {
	if old.Name != c.Name {
		if e := Log(tx, a, c.ID, "RENAME", old.Name, c.Name, "", 0); e != nil {
			return e
		}
	}
	if Strategy(old.Strategy) != c.Strategy {
		return Log(tx, a, c.ID, "STRATEGY", Strategy(old.Strategy), c.Strategy, "", 0)
	}
	return nil
}
func Edit(tx *gorm.DB, a Actor, c Cover, name, strategy string) error {
	if !ValidName(name) || strategy != Idle && strategy != Immediate {
		return Invalid
	}
	old := c
	c.Name = name
	c.Strategy = strategy
	c.Updated = time.Now().Unix()
	if e := tx.Save(&c).Error; e != nil {
		return e
	}
	return changeLog(tx, a, old, c)
}
func Delete(tx *gorm.DB, a Actor, id int64) error {
	c, e := Get(tx, a.Company, id)
	if e != nil {
		return e
	}
	def, e := Default(tx, a.Company)
	if e != nil {
		return e
	}
	var count int64
	// A temporarily changed model must not orphan an explicit binding.
	if e = tx.Table("eink_binding eb").Joins("JOIN device d ON d.id=eb.device_id AND d.account_id=eb.company AND d.command_epoch=eb.epoch AND d.status=0").Where("eb.company=? AND eb.cover_id=?", a.Company, id).Count(&count).Error; e != nil {
		return e
	}
	if def == id {
		return Problem(fmt.Sprintf("该封面为企业默认封面，请先取消或更换默认封面，另有 %d 台设备指定", count))
	}
	if count > 0 {
		return Problem(fmt.Sprintf("该封面已被 %d 台设备指定，请先解除关联", count))
	}
	c.Deleted = time.Now().Unix()
	c.DeletedBy = a.User
	if e = tx.Save(&c).Error; e != nil {
		return e
	}
	if e = Invalidate(tx, a.Company, id, 0); e != nil {
		return e
	}
	return Log(tx, a, id, "DELETE", c.Name, "", "", 0)
}

// PublishItem keeps failed replacements from changing the last good version.
func PublishItem(tx *gorm.DB, a Actor, n Naming, file string, data []byte) (Cover, string, error) {
	var c Cover
	reason, err := batchItem(tx, a, []int64{n.ID}, "REPLACE", n.Name, n.Name, "", func(item *gorm.DB) error {
		if a.Origin == "API" && n.ID > 0 {
			var count int64
			if e := Targets(item).Where("d.account_id=? AND ec.id=?", a.Company, n.ID).Select("d.id").Count(&count).Error; e != nil {
				return e
			}
			n.Impact = int(count)
		}
		var e error
		c, e = Publish(item, a, n, file, data)
		return e
	})
	if reason != "" || err != nil {
		return Cover{}, reason, err
	}
	return c, "", nil
}
