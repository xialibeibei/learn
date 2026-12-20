# 环形链表

判断单链表是否有环；若有环，再找出环的入口。约束：**时间 O(n)**，**额外空间 O(1)**。用哈希表记访问过的节点是 O(n) 空间，这里用 Floyd 快慢指针。

对应题目：

- [LeetCode 141. Linked List Cycle](https://leetcode.cn/problems/linked-list-cycle/)：是否有环
- [LeetCode 142. Linked List Cycle II](https://leetcode.cn/problems/linked-list-cycle-ii/)：返回环入口，无环返回 `null`

相关交叉阅读：[找链表中点](./middle.md)（同一套快慢指针，无环时 `fast` 会到尾）

## 目录

- [思路](#思路)
- [调用链](#调用链)
- [hasCycle](#hascycle)
- [detectCycle](#detectcycle)
- [伪代码](#伪代码)
- [逐步推演](#逐步推演)
- [Go 实现](#go-实现)
- [复杂度与边界](#复杂度与边界)

## 思路

无环时 `fast` 一定先走到 `null`。有环时 `fast` 在环里绕圈，`slow` 随后进环，两者速度差 1，终会相遇。

要找入口：相遇之后，一个指针回到 `head`，另一个留在相遇点，各走 1 步，再次相遇的节点就是环入口。

设头到入口距离 `a`，入口到相遇点 `b`，环长 `c`。相遇时 `fast` 比 `slow` 多走了整数圈：

```text
slow 走了 a + b
fast 走了 a + b + k*c
fast = 2 * slow  ⇒  a + b = k*c  ⇒  a = k*c - b
```

从 `head` 再走 `a` 步，等于从相遇点再走 `k*c - b` 步（沿环走到入口），两指针在入口碰上。

## 调用链

判环：[hasCycle](#hascycle) → 快慢指针 → 相遇则有环 / `fast` 到尾则无环

找入口：[detectCycle](#detectcycle) → [hasCycle](#hascycle) 同款相遇 → `p1` 回 head、`p2` 留相遇点 → 同步走 1 步 → 再相遇即入口

## hasCycle

只回答有没有环。`fast` 每次跳两步，必须先判断 `fast` 和 `fast.next` 非空。

流程：

1. `slow = head`，`fast = head`
2. 循环：`slow` 一步，`fast` 两步
3. `slow == fast` 则有环；`fast` 走出链表则无环

注意：初始两指针都在 `head`，必须先移动再比较，否则会把「起点相等」误判成有环。

## detectCycle

在 [hasCycle](#hascycle) 相遇之后继续找入口。无环返回 `null`。

流程：

1. 用快慢指针走到相遇（或判定无环）
2. `p1 = head`，`p2 = 相遇节点`
3. 两者各走 1 步，再次相等即为入口

## 伪代码

```text
function hasCycle(head) -> bool
    if head == null
        return false
    slow = head
    fast = head
    while fast != null and fast.next != null
        slow = slow.next
        fast = fast.next.next
        if slow == fast
            return true
    return false


function detectCycle(head) -> Node
    if head == null
        return null
    slow = head
    fast = head
    meeting = null
    while fast != null and fast.next != null
        slow = slow.next
        fast = fast.next.next
        if slow == fast
            meeting = slow
            break
    if meeting == null
        return null

    p1 = head
    p2 = meeting
    while p1 != p2
        p1 = p1.next
        p2 = p2.next
    return p1
```

## 逐步推演

链表：`A → B → C → D → E`，且 `E.next = C`（环入口是 C）。

```text
A → B → C → D → E
        ↑       |
        └───────┘
```

### 相遇

初始 `slow = A`，`fast = A`，先走再比。

| 轮次 | slow | fast | 是否相遇 |
|------|------|------|----------|
| 1 | B | C | 否 |
| 2 | C | E | 否 |
| 3 | D | D | 是（相遇点 D） |

### 找入口

`p1 = A`，`p2 = D`，各走 1 步：

| 轮次 | p1 | p2 |
|------|----|----|
| 1 | B | E |
| 2 | C | C |

再次相遇在 **C**，即环入口。

无环时 `fast` 会走到 `null`，[hasCycle](#hascycle) 返回 false，[detectCycle](#detectcycle) 返回 `null`。

## Go 实现

```go
type ListNode struct {
	Val  int
	Next *ListNode
}

func hasCycle(head *ListNode) bool {
	slow, fast := head, head
	for fast != nil && fast.Next != nil {
		slow = slow.Next
		fast = fast.Next.Next
		if slow == fast {
			return true
		}
	}
	return false
}

func detectCycle(head *ListNode) *ListNode {
	slow, fast := head, head
	for fast != nil && fast.Next != nil {
		slow = slow.Next
		fast = fast.Next.Next
		if slow == fast {
			p1, p2 := head, slow
			for p1 != p2 {
				p1 = p1.Next
				p2 = p2.Next
			}
			return p1
		}
	}
	return nil
}
```

## 复杂度与边界

| 项 | 值 |
|----|----|
| 时间 | O(n)，环内相遇不超过环长次；找入口再走 O(a) |
| 额外空间 | O(1) |
| 空链表 / 单节点无自环 | 无环 |
| 单节点自环 `head.next = head` | 第一轮移动后相遇，入口即 `head` |
| 整个链表都在环里（入口是 head） | `p1` 与 `p2` 一开始就相等，直接返回 `head` |

`detectCycle` 里若相遇点碰巧是 `head`，内层 `for p1 != p2` 不执行，返回正确。

## 相关链接

- [LeetCode 141. 环形链表](https://leetcode.cn/problems/linked-list-cycle/)
- [LeetCode 142. 环形链表 II](https://leetcode.cn/problems/linked-list-cycle-ii/)
- [链表相交](./intersect.md)（无环两条链的公共节点）
- [链表专题](./README.md)
