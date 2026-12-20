# 回文链表

判断单链表是否回文。约束：**时间 O(n)**，**额外空间 O(1)**。

不能把节点值拷进数组，也不能靠递归栈从尾往回比，那都是 O(n) 空间。单链表不能倒着走，所以要把后半段原地反转，再和前半段对拍。

对应题目：[LeetCode 234. Palindrome Linked List](https://leetcode.cn/problems/palindrome-linked-list/)

## 目录

- [思路](#思路)
- [调用链](#调用链)
- [isPalindrome](#ispalindrome)
- [reverse](#reverse)
- [伪代码](#伪代码)
- [逐步推演](#逐步推演)（[奇数](#逐步推演) / [偶数链表](#偶数链表)）
- [Go 实现](#go-实现)
- [复杂度与边界](#复杂度与边界)

## 思路

分四步（第 4 步可选，题目若不管原结构可省略）：

1. 快慢指针找中点：`slow` 走 1 步，`fast` 走 2 步。`fast` 到尾时，`slow` 停在前半段最后一个节点。后半段起点是 `slow.next`。奇数长度时，中间节点是对称轴，不参与比较。
2. 原地反转后半段，得到新头。
3. 前半从头、后半从反转后的头同时往后走，比 `val`。以后半段走完为准。
4. 再反转一次后半段，把链表恢复原状。

偶数例见 [偶数链表](#偶数链表)：`1 → 2 → 2 → 1`。奇数例见 [逐步推演](#逐步推演)：`1 → 2 → 3 → 2 → 1`（中间的 `3` 不比）。

## 调用链

[isPalindrome](#ispalindrome) → 快慢指针找中点 → [reverse](#reverse)（反转后半段） → 前后对拍 → [reverse](#reverse)（还原后半段）

## isPalindrome

入口方法。只改后半段指针，前半段头始终是原 `head`。

流程：

1. 空链表或单节点直接 `true`
2. 快慢指针：循环条件是 `fast.next != null && fast.next.next != null`，保证 `slow` 停在前半段最后一个节点
3. 调用 [reverse](#reverse) 反转 `slow.next`
4. `p1` 从 `head`、`p2` 从反转后的后半段头同步前进，有一处 `val` 不等则不是回文
5. 再调用 [reverse](#reverse) 把后半段接回 `slow.next`

## reverse

三指针原地反转：`prev` / `curr` / `next`。只占用常数指针，空间 O(1)。

流程：

1. `prev = null`，`curr = head`
2. 保存 `curr.next`，把 `curr.next` 指回 `prev`
3. `prev`、`curr` 各前进一步
4. `curr == null` 时返回 `prev`（新头）

调用链：[reverse](#reverse) → 逐节点改 `next` → 返回新头

## 伪代码

```text
function isPalindrome(head) -> bool
    if head == null or head.next == null
        return true

    slow = head
    fast = head
    while fast.next != null and fast.next.next != null
        slow = slow.next
        fast = fast.next.next

    second = reverse(slow.next)

    p1 = head
    p2 = second
    ok = true
    while p2 != null
        if p1.val != p2.val
            ok = false
            break
        p1 = p1.next
        p2 = p2.next

    slow.next = reverse(second)
    return ok


function reverse(head) -> Node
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

以 `1 → 2 → 3 → 2 → 1` 为例，节点记成 `A B C D E`。

```text
A(1) → B(2) → C(3) → D(2) → E(1) → null
```

### 找中点

初始：`slow = A`，`fast = A`

| 轮次 | 条件 | 移动后 |
|------|------|--------|
| 第 1 轮 | `fast.next=B`、`fast.next.next=C` 都非空 | `slow = B`，`fast = C` |
| 第 2 轮 | `fast.next=D`、`fast.next.next=E` 都非空 | `slow = C`，`fast = E` |
| 停止 | `fast.next.next == null` | `slow` 停在前半段最后一个节点 **C** |

后半段起点：`slow.next = D`。中间节点 **C(3)** 不参与比较。

```text
前半: A → B → C
后半: D → E
```

### 反转后半段

调用 [reverse](#reverse)，入参 `D`。`prev = null`，`curr = D`

| 轮次 | 操作 | 形态 |
|------|------|------|
| 进入 | `nxt = E`，`D.next = null` | `D → null` |
| 后移 | `prev = D`，`curr = E` | |
| 再一轮 | `nxt = null`，`E.next = D` | `E → D → null` |
| 结束 | `prev = E`，`curr = null` | 返回 `second = E` |

```text
A → B → C → D → null
              ↑
         E ───┘
second = E
```

### 对拍

`p1 = A`，`p2 = E`

| 比较 | p1 | p2 | 值 | 结果 |
|------|----|----|----|------|
| 1 | A | E | 1 vs 1 | 相等，各进一步 |
| 2 | B | D | 2 vs 2 | 相等，各进一步 |
| 停止 | C | null | — | `p2 == null`，后半走完 |

奇数长度时前半多一个中间节点 C，不比它。判定为回文。

### 还原

再调用 [reverse](#reverse) 把 `E → D` 变回 `D → E`，然后 `C.next = D`，链表恢复：

```text
A(1) → B(2) → C(3) → D(2) → E(1)
```

### 偶数链表

节点记成 `A B C D`。

```text
A(1) → B(2) → C(2) → D(1) → null
```

#### 找中点

初始：`slow = A`，`fast = A`

| 轮次 | 条件 | 移动后 |
|------|------|--------|
| 第 1 轮 | `fast.next=B`、`fast.next.next=C` 都非空 | `slow = B`，`fast = C` |
| 停止 | `fast.next=D` 非空，但 `fast.next.next == null` | `slow` 停在前半段最后一个节点 **B** |

后半段起点：`slow.next = C`。偶数长度没有中间对称轴，四个节点对半切开。

```text
前半: A → B
后半: C → D
```

和奇数的差别：`fast` 停在倒数第二个节点，而不是最后一个；`slow` 仍然是前半段最后一个节点，不需要跳过任何中间值。

#### 反转后半段

调用 [reverse](#reverse)，入参 `C`。`prev = null`，`curr = C`

| 轮次 | 操作 | 形态 |
|------|------|------|
| 进入 | `nxt = D`，`C.next = null` | `C → null` |
| 后移 | `prev = C`，`curr = D` | |
| 再一轮 | `nxt = null`，`D.next = C` | `D → C → null` |
| 结束 | `prev = D`，`curr = null` | 返回 `second = D` |

```text
A → B → C → null
          ↑
     D ───┘
second = D
```

#### 对拍

`p1 = A`，`p2 = D`

| 比较 | p1 | p2 | 值 | 结果 |
|------|----|----|----|------|
| 1 | A | D | 1 vs 1 | 相等，各进一步 |
| 2 | B | C | 2 vs 2 | 相等，各进一步 |
| 停止 | C | null | — | `p2 == null`，后半走完 |

没有多出来的中间节点，前半、后半长度相同。判定为回文。

#### 还原

再调用 [reverse](#reverse) 把 `D → C` 变回 `C → D`，然后 `B.next = C`，链表恢复：

```text
A(1) → B(2) → C(2) → D(1)
```

奇数 vs 偶数对照：

| | 奇数 `1→2→3→2→1` | 偶数 `1→2→2→1` |
|--|------------------|----------------|
| `fast` 停下时 | 最后一个节点 | 倒数第二个节点 |
| `slow` | 中间节点（前半最后一个） | 前半最后一个 |
| 是否跳过中间值 | 是，中间节点不参与对拍 | 否，对半切开 |
| 对拍轮数 | 后半长度（2） | 后半长度（2） |

## Go 实现

```go
type ListNode struct {
	Val  int
	Next *ListNode
}

func isPalindrome(head *ListNode) bool {
	if head == nil || head.Next == nil {
		return true
	}

	slow, fast := head, head
	for fast.Next != nil && fast.Next.Next != nil {
		slow = slow.Next
		fast = fast.Next.Next
	}

	second := reverse(slow.Next)

	p1, p2 := head, second
	ok := true
	for p2 != nil {
		if p1.Val != p2.Val {
			ok = false
			break
		}
		p1 = p1.Next
		p2 = p2.Next
	}

	slow.Next = reverse(second)
	return ok
}

func reverse(head *ListNode) *ListNode {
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

| 步骤 | 时间 | 额外空间 |
|------|------|----------|
| 找中点 | O(n) | O(1) |
| [reverse](#reverse) 后半 | O(n) | O(1) |
| 对拍 | O(n) | O(1) |
| 再 [reverse](#reverse) | O(n) | O(1) |
| 合计 | **O(n)** | **O(1)** |

O(1) 指**额外**空间。改的是原链表指针。若面试要求「函数返回后链表不变」，对拍后再反转一次后半段，复杂度不变。

边界：

- 空链表或单节点：直接 `true`
- 反转只动后半段；还原时把新头接回 `slow.next`，避免环
- 比较循环以较短的后半段为准，避免奇数长度多比一次中间节点

## 相关链接

- [LeetCode 234. 回文链表](https://leetcode.cn/problems/palindrome-linked-list/)
- [反转链表](./reverse.md)、[找链表中点](./middle.md)、[环形链表](./cycle.md)
- [链表专题](./README.md)
