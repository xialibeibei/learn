package feed

import "errors"

var (
	// ErrInvalidArgument 入参非法
	ErrInvalidArgument = errors.New("参数非法")
	// ErrAuthorNotFound 作者不存在
	ErrAuthorNotFound = errors.New("作者不存在")
	// ErrVideoNotFound 视频不存在
	ErrVideoNotFound = errors.New("视频不存在")
	// ErrVideoStatusConflict 视频状态不允许该操作, 通常是重复审核
	ErrVideoStatusConflict = errors.New("视频状态不允许该操作")
	// ErrAlreadyFollowed 已经关注过
	ErrAlreadyFollowed = errors.New("已经关注过")
)
