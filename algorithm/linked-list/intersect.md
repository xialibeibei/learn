# 链表相交

给定两个单链表头，返回它们第一个相交节点；不相交返回 `null`。约束：**时间 O(m+n)**，**额外空间 O(1)**。用哈希表记访问过的节点是 O(m+n) 空间，这里让两个指针把两条链都走一遍。

相交指的是**节点地址相同**（从某节点起两条链共用后缀），不是节点值相等。题目保证无环。

对应题目：[LeetCode 160. Intersection of Two Linked Lists](https://leetcode.cn/problems/intersection-of-two-linked-lists/)

相关交叉阅读：[环形链表](./cycle.md)（有环时不能用本方法直接切链）

## 目录

- [思路](#思路)
- [调用链](#调用链)
- [getIntersectionNode](#getintersectionnode)
- [伪代码](#伪代码)
- [逐步推演](#逐步推演)
- [Go 实现](#go-实现)
- [复杂度与边界](#复杂度与边界)

## 思路

两条链长度可能不同，相交点之前的前缀一长一短。若先对齐长度再同步走，需要先数一遍长度。更省事的写法：

- `pA` 走完 A 立刻接到 B 的头
- `pB` 走完 B 立刻接到 A 的头

两人走的总路程都是 `len(A) + len(B)`。若有交点，第二段会同时走到那个节点；若无交点，同时走到 `null`。

设 A 独有长度 `a`，B 独有长度 `b`，公共后缀 `c`：

```text
pA 路径: a + c + b
pB 路径: b + c + a
```

两边相等，第一次碰上就是交点（或都是 `null`）。

另一种等价写法：先算长度差，长链先走 `|a-b|` 步再一起走。空间同样 O(1)，代码多一次计数。本文用换头法。

## 调用链

[getIntersectionNode](#getintersectionnode) → `pA` / `pB` 同步前进一步 → 走到 `null` 则换到另一条链的头 → 相等则返回（交点或 `null`）

## getIntersectionNode

入口方法。两个指针，不改链表结构。

流程：

1. `pA = headA`，`pB = headB`
2. 循环直到 `pA == pB`
3. 各自前进一步；若走到 `null`，下一步接到另一条链的头
4. 返回 `pA`（相交节点或 `null`）

`pA == pB` 包含三种情况：交点、都是 `null`（不相交）、其中一条为空时另一条走完也变 `null`。

## 伪代码

```text
function getIntersectionNode(headA, headB) -> Node
    if headA == null or headB == null
        return null
    pA = headA
    pB = headB
    while pA != pB
        if pA == null
            pA = headB
        else
            pA = pA.next
        if pB == null
            pB = headA
        else
            pB = pB.next
    return pA
```

注意：换头发生在指针**已经是 `null` 的那一次循环**，不要写成 `pA.next == null` 时提前换，否则不相交时可能死循环（永远碰不上同一个 `null`）。

## 逐步推演

### 有交点

```text
A 链: A1 → A2 → C1 → C2 → C3
B 链: B1 → C1 → C2 → C3
交点: C1
```

`a=2`，`b=1`，`c=3`。两边都走 `2+1+3=6` 步后碰上。

| 步 | pA | pB |
|----|----|----|
| 初始 | A1 | B1 |
| 1 | A2 | C1 |
| 2 | C1 | C2 |
| 3 | C2 | C3 |
| 4 | C3 | null |
| 5 | null | A1（B 走完接到 A） |
| 6 | B1（A 走完接到 B） | A2 |
| 7 | C1 | C1 |

返回 **C1**。

### 无交点

```text
A: 1 → 2 → 3
B: 4 → 5
```

两边走完 `3+2=5` 步后都变成 `null`，`pA == pB == null`，返回 `null`。

| 步 | pA | pB |
|----|----|----|
| 初始 | 1 | 4 |
| … | … | … |
| 结束 | null | null |

## Go 实现

```go
type ListNode struct {
	Val  int
	Next *ListNode
}

func getIntersectionNode(headA, headB *ListNode) *ListNode {
	if headA == nil || headB == nil {
		return nil
	}
	pA, pB := headA, headB
	for pA != pB {
		if pA == nil {
			pA = headB
		} else {
			pA = pA.Next
		}
		if pB == nil {
			pB = headA
		} else {
			pB = pB.Next
		}
	}
	return pA
}
```

## 复杂度与边界

| 项 | 值 |
|----|----|
| 时间 | O(m+n)，最多各走一遍两条链 |
| 额外空间 | O(1) |
| 其中一条为空 | 直接 `null` |
| 不相交 | 同时走到 `null` |
| 交点是某一条的头 | 短的那条走完接到长的头后对齐，仍会碰上 |
| 有环 | 本题保证无环；有环见 [detectCycle](./cycle.md#detectcycle) |

不要用 `Val` 判断相交。两条链可以有相同值但不共享节点。

## 相关链接

- [LeetCode 160. 相交链表](https://leetcode.cn/problems/intersection-of-two-linked-lists/)
- [链表专题](./README.md)
