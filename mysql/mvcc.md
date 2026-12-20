# MySQL InnoDB MVCC

## 1. 是什么

**MVCC（Multi-Version Concurrency Control，多版本并发控制）** 让读写尽量不互相阻塞：

- 写操作通过 **undo log** 保留行的历史版本
- 读操作按隔离级别构造 **Read View**，在版本链上找到「自己可见」的那一版

核心收益：普通 `SELECT`（快照读）在 RC / RR 下通常**不加行锁**，提高并发。

> MVCC 是 InnoDB 的机制，主要服务于 **Read Committed** 与 **Repeatable Read**。Read Uncommitted 直接读最新、Serializable 倾向锁，都不靠典型 MVCC 快照读模型。

相关：[redo / undo log](redolog_undolog.md)、[README 事务与隔离级别](README.md)。

---

## 2. 快照读 vs 当前读

| 类型 | 典型 SQL | 读什么 | 是否加锁 |
|------|----------|--------|----------|
| **快照读** | 普通 `SELECT` | 按 Read View 可见的历史版本 | 一般不加行锁 |
| **当前读** | `SELECT ... FOR UPDATE` / `LOCK IN SHARE MODE`、`UPDATE`、`DELETE` | 最新已提交版本（并加锁） | 加锁 |

```sql
-- 快照读：走 MVCC
SELECT * FROM account WHERE id = 1;

-- 当前读：读最新 + 加锁（防其它事务再改）
SELECT * FROM account WHERE id = 1 FOR UPDATE;
UPDATE account SET balance = balance - 100 WHERE id = 1;
```

幻读、写写冲突等场景，往往要靠**当前读 + 间隙锁 / Next-Key Lock**，不能只靠 MVCC。

---

## 3. 实现三件套

```mermaid
flowchart LR
    A[聚簇索引行] --> B[隐藏列 DB_TRX_ID / DB_ROLL_PTR]
    B --> C[undo log 版本链]
    D[事务 Read View] --> E[沿版本链判断可见性]
    C --> E
    E --> F[返回可见版本 / 认为行不可见]
```

### 3.1 隐藏列

InnoDB 聚簇索引行额外包含（概念上）：

| 隐藏列 | 含义 |
|--------|------|
| `DB_TRX_ID` | 最后一次修改该行的事务 ID |
| `DB_ROLL_PTR` | 回滚指针，指向 undo log 中上一个版本 |
| `DB_ROW_ID` | 无主键且无合适唯一索引时内部生成的行 ID |

### 3.2 undo log 版本链

更新 / 删除时，旧值写入 undo，新行的 `DB_ROLL_PTR` 指向旧版本，形成链表：

```text
当前行 (trx=100, balance=80)
    ↑ roll_ptr
undo: (trx=90, balance=100)
    ↑ roll_ptr
undo: (trx=80, balance=50)
    ...
```

- **UPDATE**：undo 里是改之前的旧行图像  
- **DELETE**：标记删除，旧版本仍可在链上被快照读看到（未清理前）  
- **INSERT**：回滚时用 undo 删除该行；其它事务的可见性按提交与否判断  

undo 同时支撑：**事务回滚** + **MVCC 读历史版本**。详见 [redolog_undolog.md](redolog_undolog.md)。

### 3.3 Read View（读视图）

事务进行快照读时生成 Read View，核心是一组事务 ID 边界（实现细节随版本略有差异，概念如下）：

| 字段（概念） | 含义 |
|--------------|------|
| `m_ids` | 生成 Read View 时，尚未提交的活跃事务 ID 列表 |
| `min_trx_id` | 活跃事务中最小的 ID |
| `max_trx_id` | 生成时将分配给下一个事务的 ID（高水位） |
| `creator_trx_id` | 创建该 Read View 的事务自己的 ID |

### 3.4 可见性判断：[visibilityCheck](#34-可见性判断visibilitycheck)

调用链：快照读 → 取行 `DB_TRX_ID` → [visibilityCheck](#34-可见性判断visibilitycheck) → 不可见则沿 `DB_ROLL_PTR` 找上一版 → 直到可见或结束

对版本链上某个版本的 `trx_id`：

| 条件 | 结论 |
|------|------|
| `trx_id == creator_trx_id` | 自己改的，**可见** |
| `trx_id < min_trx_id` | 生成视图前已提交，**可见** |
| `trx_id >= max_trx_id` | 生成视图后才启动的事务，**不可见** |
| `min_trx_id <= trx_id < max_trx_id` | 若在 `m_ids` 活跃列表中 → **不可见**；否则（已提交）→ **可见** |

找不到可见版本 → 该行对当前快照读不存在（或已删除）。

---

## 4. RC 与 RR 的关键差别

两者都用 MVCC，差别在于 **Read View 何时生成**：

| 隔离级别 | Read View 策略 | 效果 |
|----------|----------------|------|
| **READ COMMITTED** | **每条** `SELECT` 语句开始时新建 | 能读到其它事务**已提交**的修改 → 允许不可重复读 |
| **REPEATABLE READ**（MySQL 默认） | 事务中**第一次**快照读时生成，整事务复用 | 多次普通 `SELECT` 看到同一快照 → 可重复读 |

```mermaid
sequenceDiagram
    participant A as 事务 A
    participant B as 事务 B
    participant DB as 数据行

    Note over A,DB: RR：A 第一次 SELECT 生成 Read View
    A->>DB: SELECT（建立 Read View）
    B->>DB: UPDATE + COMMIT
    A->>DB: SELECT（仍用旧 Read View）
    Note over A: 读到旧版本，可重复读

    Note over A,DB: RC：每次 SELECT 新 Read View
    A->>DB: SELECT（Read View1）
    B->>DB: UPDATE + COMMIT
    A->>DB: SELECT（Read View2）
    Note over A: 可能读到 B 提交后的新值
```

---

## 5. 示例演练

准备数据：

```sql
CREATE TABLE account (
  id INT PRIMARY KEY,
  balance INT NOT NULL
) ENGINE=InnoDB;

INSERT INTO account VALUES (1, 100);
```

### 5.1 RR 下可重复读（快照读）

| 时刻 | 事务 A（RR） | 事务 B |
|------|--------------|--------|
| T1 | `BEGIN; SELECT balance FROM account WHERE id=1;` → **100** | |
| T2 | | `BEGIN; UPDATE account SET balance=80 WHERE id=1; COMMIT;` |
| T3 | `SELECT balance FROM account WHERE id=1;` → 仍 **100** | |
| T4 | `COMMIT;` | |

说明：T1 生成 Read View 后，B 的提交对 A 的快照读不可见，沿 undo 读到旧版本 100。

### 5.2 RC 下读到已提交变更

```sql
SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED;
```

| 时刻 | 事务 A（RC） | 事务 B |
|------|--------------|--------|
| T1 | `BEGIN; SELECT ...` → 100 | |
| T2 | | `UPDATE ... SET balance=80; COMMIT;` |
| T3 | `SELECT ...` → **80** | |

### 5.3 当前读会看到最新

即便在 RR：

```sql
-- 事务 A
BEGIN;
SELECT balance FROM account WHERE id = 1;           -- 快照：可能仍是 100
SELECT balance FROM account WHERE id = 1 FOR UPDATE; -- 当前读：看到 B 已提交的 80，并加锁
```

---

## 6. MVCC 与脏读 / 不可重复读 / 幻读

| 问题 | MVCC 快照读能否解决 | 说明 |
|------|---------------------|------|
| 脏读 | 能（RC/RR） | 未提交事务在活跃列表中，其修改不可见 |
| 不可重复读 | RR 能，RC 不能 | 差别在 Read View 是否复用 |
| 幻读 | **快照读下 RR 基本可避免「读到新插入行」** | 同一 Read View 看不到视图之后提交的 insert；但**当前读**防幻要靠间隙锁 / Next-Key Lock |

注意：

1. README 表格里「RR 不防幻读」多指**标准定义 / 或当前读场景**；InnoDB 在 RR 下对加锁读用了 Next-Key Lock，能大幅抑制幻读。  
2. 不要认为「开了 RR + MVCC 就绝对无幻读」——混用快照读与当前读、或特殊语句时仍要具体分析。

---

## 7. 和锁、undo 清理的关系

| 点 | 说明 |
|----|------|
| 读写并发 | 快照读不堵普通写；写写仍要行锁 |
| undo 膨胀 | 长事务一直不提交 → 旧版本不能清理 → 历史链表变长、查询变慢、磁盘涨 |
| 实践 | 避免超长未提交事务；合理拆事务；监控 `history list length` 等 |

```sql
-- 查看隔离级别
SELECT @@transaction_isolation;
-- MySQL 5.7 及更早可能是：
SELECT @@tx_isolation;
```

---

## 8. 小结

| 问题 | 答案 |
|------|------|
| MVCC 靠什么实现？ | 隐藏列 + undo 版本链 + Read View |
| 普通 SELECT 为什么快？ | 快照读，通常不加行锁 |
| RR 如何可重复读？ | 事务内首次快照读创建 Read View 并复用 |
| RC 为何可能每次读到不同值？ | 每条语句新 Read View |
| 和 undo 的关系？ | undo 既回滚也提供历史版本，见 [redolog_undolog.md](redolog_undolog.md) |

## 9. 延伸阅读

- [InnoDB 事务模型（官方）](https://dev.mysql.com/doc/refman/8.0/en/innodb-transaction-model.html)
- [Consistent Nonlocking Reads（官方）](https://dev.mysql.com/doc/refman/8.0/en/innodb-consistent-read.html)
