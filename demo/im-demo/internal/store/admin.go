package store

import (
	"context"
	"fmt"
)

// Reset 清空全部私信数据, 仅供 demo 反复做对照实验。
//
// 用 TRUNCATE 而不是 DELETE, 顺带把 t_im_user_seq 也清掉:
// seq 水位不重置的话, 重来一轮时 seq 会接着上次涨, 对不上实验里的预期数字。
// 生产环境永远不会有这个接口。
func (s *Store) Reset(ctx context.Context) error {
	tables := []string{"t_im_inbox", "t_im_message", "t_im_conversation", "t_im_user_seq"}
	for _, t := range tables {
		if _, err := s.db.ExecContext(ctx, "TRUNCATE TABLE "+t); err != nil {
			return fmt.Errorf("清空表 %s 失败: %w", t, err)
		}
	}
	return nil
}
