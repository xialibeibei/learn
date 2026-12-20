package store

import "errors"

var (
	// ErrAuthorNotFound 作者不存在
	ErrAuthorNotFound = errors.New("作者不存在")
	// ErrVideoNotFound 视频不存在
	ErrVideoNotFound = errors.New("视频不存在")
	// ErrVideoStatusConflict 视频当前状态不允许该操作(状态机的前置条件不满足)
	ErrVideoStatusConflict = errors.New("视频状态不允许该操作")
	// ErrTaskNotFound 没有可领取的扩散任务
	ErrTaskNotFound = errors.New("没有可领取的扩散任务")
	// ErrDuplicateTask 该视频的扩散任务已存在, 幂等命中
	ErrDuplicateTask = errors.New("扩散任务已存在")
	// ErrAlreadyFollowed 已经关注过, 幂等命中
	ErrAlreadyFollowed = errors.New("已经关注过")
)
