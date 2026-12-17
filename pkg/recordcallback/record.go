// Package recordcallback 统一三代录音客户回调的字段、文件选择和链接策略。
package recordcallback

import (
	"net/url"
	"strings"

	"github.com/sidchai/compkg/pkg/timex"
)

const AudioInform = "AUDIO_INFORM"

// Item 是自动回调、手动重推和失败重试共用的录音数据项。
type Item struct {
	DeviceNo                string `json:"deviceNo"`                // 设备号
	EventId                 string `json:"eventId"`                 // 录音id
	MinioId                 string `json:"minioId"`                 // 录音文件MD5校验码
	OrderNo                 string `json:"orderNo"`                 // 工单号
	FileName                string `json:"fileName"`                // 录音文件名
	FileSize                int    `json:"fileSize"`                // 录音文件大小 单位为字节
	StartTime               string `json:"startTime"`               // 录音开始时间
	StopTime                string `json:"stopTime"`                // 录音结束时间
	Seconds                 int    `json:"seconds"`                 // 录音时长，秒
	FileUrl                 string `json:"fileUrl"`                 // 录音文件
	LeftChannelFileUrl      string `json:"leftChannelFileUrl"`      // 人声分离后的目标人录音
	RightChannelFileUrl     string `json:"rightChannelFileUrl"`     // 右声道录音文件
	LeftFileUrl             string `json:"leftFileUrl"`             // 原始录音文件
	TransformedFileUrl      string `json:"transformedFileUrl"`      // 左声道变调录音文件，无变调时为空
	Seq                     int    `json:"seq"`                     // 切片序号
	EndMark                 int    `json:"endMark"`                 // 结束标识
	SliceMark               *int   `json:"sliceMark,omitempty"`     // 切片标识 0-不是切片录音 1-是切片录音
	SeqFlag                 int    `json:"seqFlag"`                 // 是否强制切分
	RecType                 int    `json:"recType"`                 // 录音类型 0-音频 1-声纹
	WsUrl                   string `json:"wsUrl,omitempty"`         // websocket url
	AudioFileExpirationTime string `json:"audioFileExpirationTime"` // 文件链接过期时间
	BluetoothOrderNo        string `json:"bluetoothOrderNo"`        // 蓝牙工单号
	RecordStartType         int    `json:"recordStartType"`         // 录音开启方式 0-未知 1-本地 2-远程 3-蓝牙 4-切片 5-自动 6-声纹 7-按键
}

// Source 仅接收数据库中的原始文件地址，禁止传上次回调中的密文或签名链接。
type Source struct {
	Name, Original, Right, Stereo, Worker, Other, Transformed string
}

// SetFiles 按录音实际产物填充字段。分离结果不完整或与变声混用时保留原音。
func (item *Item) SetFiles(src Source) {
	item.FileName, item.FileUrl = src.Name, src.Original
	item.LeftFileUrl, item.LeftChannelFileUrl, item.RightChannelFileUrl, item.TransformedFileUrl = "", "", "", ""
	item.AudioFileExpirationTime = ""
	if src.Original == "" {
		// 开始通知没有文件，保留原录音名，不补扩展名和过期时间。
		return
	}
	separated := src.Stereo != "" && src.Worker != "" && src.Other != ""
	switch {
	case separated && src.Transformed != "":
		// 混合产物无法对应到单一录音类型，按原音回调。
	case separated:
		item.FileUrl, item.LeftFileUrl = src.Stereo, src.Original
		item.LeftChannelFileUrl, item.RightChannelFileUrl = src.Worker, src.Other
	case src.Transformed != "":
		item.TransformedFileUrl = src.Transformed
	case src.Right != "":
		// 历史双声道录音有独立右声道，不依赖人声分离任务。
		item.RightChannelFileUrl = src.Right
		if src.Stereo != "" {
			item.FileUrl, item.LeftFileUrl = src.Stereo, src.Original
		}
	}
	item.FileName = src.Name + ".MP3"
	if u, err := url.Parse(item.FileUrl); err == nil {
		if name := u.Path[strings.LastIndexByte(u.Path, '/')+1:]; name != "" {
			item.FileName = name
		}
	}
}

// NewItem 按原始录音计算时间、切片标志和文件映射。签名和加密在字段确定后进行。
func NewItem(meta Item, start, stop int64, src Source) Item {
	if start > 0 {
		meta.StartTime = timex.GetTimeByTimestamp(start)
	}
	if stop > 0 {
		meta.StopTime = timex.GetTimeByTimestamp(stop)
	}
	mark := 1
	if meta.Seq == 1 && meta.EndMark == 1 {
		mark = 0
	}
	meta.SliceMark = &mark
	meta.SetFiles(src)
	return meta
}
