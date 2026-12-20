# 反转链表

把单链表原地反转，返回新头。约束：**时间 O(n)**，**额外空间 O(1)**。

递归反转也是 O(n) 时间，但调用栈是 O(n) 空间，不满足 O(1)。这里用三指针迭代。

对应题目：[LeetCode 206. Reverse Linked List](https://leetcode.cn/problems/reverse-linked-list/)

相关交叉阅读：[找链表中点](./middle.md)、[回文链表](./palindrome.md)（后半段就是调用本方法）

## 目录

- [思路](#思路)
- [调用链](#调用链)
- [reverseList](#reverselist)
- [伪代码](#伪代码)
- [逐步推演](#逐步推演)
- [Go 实现](#go-实现)
- [复杂度与边界](#复杂度与边界)

## 思路

每个节点的 `next` 原本指向后继。反转就是把这条边拨回去：当前节点指向前驱。需要先把后继存下来，否则链会断。

三个指针：

- `prev`：已经反转好的新链的头（初始 `null`）
- `curr`：正在处理的节点
- `nxt`：`curr` 原来的后继，防止断链

循环直到 `curr == null`，此时 `prev` 就是新头。

## 调用链

[reverseList](#reverselist) → 保存 `nxt` → 改 `curr.next` 指向 `prev` → `prev` / `curr` 前进一步 → 返回 `prev`

回文链表里的用法：[isPalindrome](./palindrome.md#ispalindrome) → [reverseList](#reverselist)（反转后半段） → 对拍 → [reverseList](#reverselist)（还原）

## reverseList

入口方法。只改 `next` 指针，不新建节点。

流程：

1. `prev = null`，`curr = head`
2. 循环：`nxt = curr.next`，`curr.next = prev`，然后 `prev = curr`，`curr = nxt`
3. `curr == null` 时返回 `prev`

空链表或单节点：循环不执行或只跑一轮，结果正确。

## 伪代码

```text
function reverseList(head) -> Node
    prev = null
    curr = head
    while curr != null
        nxt = curr.next
        curr.next = prev
        prev = curr
        curr = nxt
    return prev
```

## 逐步推演

以 `1 → 2 → 3` 为例，节点记成 `A B C`。

```text
A(1) → B(2) → C(3) → null
```

初始：`prev = null`，`curr = A`

| 轮次 | nxt | 改边 | 移动后 | 形态 |
|------|-----|------|--------|------|
| 1 | B | `A.next = null` | `prev = A`，`curr = B` | `A → null`，`B → C` |
| 2 | C | `B.next = A` | `prev = B`，`curr = C` | `B → A → null`，`C → null`（即将改） |
| 3 | null | `C.next = B` | `prev = C`，`curr = null` | `C → B → A → null` |

返回 `prev = C`，即 `3 → 2 → 1`。

## Go 实现

```go
type ListNode struct {
	Val  int
	Next *ListNode
}

func reverseList(head *ListNode) *ListNode {
	var prev *ListNode
	curr := head
	for curr != nil {
		nxt := curr.Next
		curr.Next = prev
		prev = curr
		curr = nxt
	}
	return prev
}
```

## 复杂度与边界

| 项 | 值 |
|----|----|
| 时间 | O(n)，每个节点恰好处理一次 |
| 额外空间 | O(1)，三个指针 |
| 空 / 单节点 | 返回原 `head` |
| 递归写法 | 时间 O(n)，空间 O(n)，面试若卡空间不要用 |

## 相关链接

- [LeetCode 206. 反转链表](https://leetcode.cn/problems/reverse-linked-list/)
- [链表专题](./README.md)
