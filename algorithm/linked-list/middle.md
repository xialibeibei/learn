# 找链表中点

返回单链表的中间节点。约束：**时间 O(n)**，**额外空间 O(1)**。只能遍历一遍，不能先数长度再走 `n/2`（那是两遍 O(n)，空间也是 O(1)，但面试默认要快慢指针一遍走完）。

对应题目：[LeetCode 876. Middle of the Linked List](https://leetcode.cn/problems/middle-of-the-linked-list/)

偶数长度时，876 约定返回**两个中点里靠后的那个**。回文链表要的是前半段最后一个节点，停法略有不同，见下文对照。

相关交叉阅读：[反转链表](./reverse.md)、[回文链表](./palindrome.md)、[环形链表](./cycle.md)（同一套快慢指针）

## 目录

- [思路](#思路)
- [调用链](#调用链)
- [middleNode](#middlenode)
- [伪代码](#伪代码)
- [逐步推演](#逐步推演)
- [和回文链表停法的差别](#和回文链表停法的差别)
- [Go 实现](#go-实现)
- [复杂度与边界](#复杂度与边界)

## 思路

`slow` 每次走 1 步，`fast` 每次走 2 步。`fast` 走到尾时，`slow` 正好在中点。

- 奇数：`fast` 停在最后一个节点，`slow` 停在正中间
- 偶数：`fast` 停在 `null`，`slow` 停在**第二个中点**（876 的定义）

不需要知道链表长度，也不需要额外数组。

## 调用链

[middleNode](#middlenode) → `fast` 走两步 / `slow` 走一步 → `fast` 到尾 → 返回 `slow`

回文链表：[isPalindrome](./palindrome.md#ispalindrome) → 快慢指针（停在前半最后一个） → [reverseList](./reverse.md#reverselist)

## middleNode

入口方法。循环条件写成 `fast != null && fast.next != null`，保证 `fast` 能一次走两步。

流程：

1. `slow = head`，`fast = head`
2. 当 `fast` 和 `fast.next` 都非空：`slow = slow.next`，`fast = fast.next.next`
3. 返回 `slow`

## 伪代码

```text
function middleNode(head) -> Node
    slow = head
    fast = head
    while fast != null and fast.next != null
        slow = slow.next
        fast = fast.next.next
    return slow
```

## 逐步推演

### 奇数：`1 → 2 → 3 → 2 → 1`

节点 `A B C D E`。初始 `slow = A`，`fast = A`

| 轮次 | fast 能否走两步 | 移动后 |
|------|-----------------|--------|
| 1 | `fast=A`，`fast.next=B` 非空 | `slow = B`，`fast = C` |
| 2 | `fast=C`，`fast.next=D` 非空 | `slow = C`，`fast = E` |
| 停止 | `fast.next == null` | 返回 **C**（正中间） |

### 偶数：`1 → 2 → 2 → 1`

节点 `A B C D`。初始 `slow = A`，`fast = A`

| 轮次 | fast 能否走两步 | 移动后 |
|------|-----------------|--------|
| 1 | `fast=A`，`fast.next=B` 非空 | `slow = B`，`fast = C` |
| 2 | `fast=C`，`fast.next=D` 非空 | `slow = C`，`fast = null` |
| 停止 | `fast == null` | 返回 **C**（第二个中点） |

## 和回文链表停法的差别

回文要对拍前半和后半，需要 `slow` 停在**前半段最后一个节点**，后半段从 `slow.next` 开始反转。循环条件改成 `fast.next != null && fast.next.next != null`，偶数时 `slow` 会停在第一个中点。

| | [middleNode](#middlenode)（876） | [isPalindrome](./palindrome.md#ispalindrome) |
|--|-------------------------------|-----------------------------------------------|
| 循环条件 | `fast != null && fast.next != null` | `fast.next != null && fast.next.next != null` |
| 奇数 `1→2→3→2→1` | 返回中间节点 C | `slow` 也在 C，后半从 D 开始（C 不参与对拍） |
| 偶数 `1→2→2→1` | 返回第二个中点 C | `slow` 停在 B，后半从 C 开始 |

调用链对照：[middleNode](#middlenode) 直接返回中点；[isPalindrome](./palindrome.md#ispalindrome) 用同一套快慢指针，但多停一轮条件，好把后半段完整切出来。

## Go 实现

```go
type ListNode struct {
	Val  int
	Next *ListNode
}

func middleNode(head *ListNode) *ListNode {
	slow, fast := head, head
	for fast != nil && fast.Next != nil {
		slow = slow.Next
		fast = fast.Next.Next
	}
	return slow
}
```

## 复杂度与边界

| 项 | 值 |
|----|----|
| 时间 | O(n) |
| 额外空间 | O(1) |
| 单节点 | 返回该节点 |
| 两节点 | 返回第二个（876 定义） |

## 相关链接

- [LeetCode 876. 链表的中间结点](https://leetcode.cn/problems/middle-of-the-linked-list/)
- [链表专题](./README.md)
