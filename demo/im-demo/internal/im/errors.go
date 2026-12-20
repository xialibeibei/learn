package im

import "errors"

var (
	// ErrInvalidArgument 入参不合法
	ErrInvalidArgument = errors.New("参数不合法")
	// ErrContentTooLong 消息内容超长
	ErrContentTooLong = errors.New("消息内容超长")
	// ErrSendToSelf 不支持给自己发消息
	ErrSendToSelf = errors.New("不能给自己发私信")
)
