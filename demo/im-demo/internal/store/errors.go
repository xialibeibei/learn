package store

import "errors"

var (
	// ErrMessageNotFound 消息不存在
	ErrMessageNotFound = errors.New("消息不存在")
	// ErrConversationNotFound 会话不存在
	ErrConversationNotFound = errors.New("会话不存在")
	// ErrNotSender 只有发送者本人能撤回自己的消息
	ErrNotSender = errors.New("不是该消息的发送者")
)
