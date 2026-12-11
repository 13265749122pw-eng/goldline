-- IB 反佣系统表结构 (PostgreSQL 15+)，设计说明见 README.md。
--
-- 约定:
--   金额 NUMERIC(24,8)，手数 NUMERIC(20,8)，时间一律 timestamptz (UTC)。
--   带生效时间的关系用 tstzrange + EXCLUDE 约束保证不重叠 (需要 btree_gist)。
--   rebate_entry / ledger_posting / trade_deal 只追加: 金额字段不 UPDATE。

CREATE EXTENSION IF NOT EXISTS btree_gist;

-- ============================================================
-- 1. 基础数据
-- ============================================================

CREATE TABLE mt_server (
    id              SMALLSERIAL PRIMARY KEY,
    code            TEXT        NOT NULL UNIQUE,          -- 'LIVE-01'
    platform        TEXT        NOT NULL DEFAULT 'MT5' CHECK (platform IN ('MT4', 'MT5')),
    env             TEXT        NOT NULL CHECK (env IN ('live', 'demo')),
    time_zone       TEXT        NOT NULL,                 -- IANA 时区，含夏令时规则，如 'Europe/Athens' (UTC+2/+3)
    ingest_enabled  BOOLEAN     NOT NULL DEFAULT true,    -- 可单独暂停采集
    rebate_enabled  BOOLEAN     NOT NULL DEFAULT true,    -- 可单独暂停返佣
    created_at      timestamptz NOT NULL DEFAULT now()
);

-- CRM 已有用户表时，删掉这张表，外键指向现有表
CREATE TABLE crm_user (
    id          BIGSERIAL PRIMARY KEY,
    email       TEXT        NOT NULL UNIQUE,
    real_name   TEXT,
    kyc_status  TEXT        NOT NULL DEFAULT 'PENDING',
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE account_type (
    id                SMALLSERIAL PRIMARY KEY,
    code              TEXT          NOT NULL UNIQUE,      -- STANDARD / ECN / CENT ...
    name              TEXT          NOT NULL,
    rebatable         BOOLEAN       NOT NULL DEFAULT true,
    -- 单笔成交返佣合计 ≤ 平台收入 × 它；NULL = 不设上限 (必须显式设置)
    max_payout_ratio  NUMERIC(6,4)  CHECK (max_payout_ratio IS NULL OR max_payout_ratio BETWEEN 0 AND 1),
    cent_account      BOOLEAN       NOT NULL DEFAULT false -- 美分账户: 金额 /100
);

-- MT5 group → 账户类型；pattern 支持 MT5 风格通配符 (real\std\*)，priority 小的优先
CREATE TABLE mt_group_mapping (
    id               SERIAL PRIMARY KEY,
    server_id        SMALLINT NOT NULL REFERENCES mt_server(id),
    group_pattern    TEXT     NOT NULL,
    account_type_id  SMALLINT REFERENCES account_type(id), -- NULL = 明确不返佣
    priority         INT      NOT NULL DEFAULT 100,
    UNIQUE (server_id, group_pattern)
);

CREATE TABLE trading_account (
    id               BIGSERIAL PRIMARY KEY,
    server_id        SMALLINT    NOT NULL REFERENCES mt_server(id),
    login            BIGINT      NOT NULL,
    user_id          BIGINT      NOT NULL REFERENCES crm_user(id),
    mt_group         TEXT        NOT NULL,
    account_type_id  SMALLINT    REFERENCES account_type(id),
    currency         CHAR(3)     NOT NULL,              -- 账户币种；美分账户用 'USC'
    is_internal      BOOLEAN     NOT NULL DEFAULT false, -- 测试/内部账户，不返佣
    status           TEXT        NOT NULL DEFAULT 'ACTIVE',
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (server_id, login)
);
CREATE INDEX ON trading_account (user_id);

CREATE TABLE symbol_group (
    id    SMALLSERIAL PRIMARY KEY,
    code  TEXT NOT NULL UNIQUE,                          -- GOLD / SILVER / FX_MAJOR ...
    name  TEXT NOT NULL
);

-- 交易服务器上的品种 (带后缀) → 归一品种
CREATE TABLE symbol (
    id               SERIAL PRIMARY KEY,
    server_id        SMALLINT      NOT NULL REFERENCES mt_server(id),
    mt_symbol        TEXT          NOT NULL,              -- 'XAUUSD.r'
    base_symbol      TEXT          NOT NULL,              -- 'XAUUSD'
    symbol_group_id  SMALLINT      REFERENCES symbol_group(id),
    contract_size    NUMERIC(20,8) NOT NULL,              -- 黄金一般 100
    point            NUMERIC(20,10) NOT NULL,             -- 最小报价单位，如 0.01
    profit_currency  CHAR(3)       NOT NULL,              -- 点值的币种
    UNIQUE (server_id, mt_symbol)
);

-- 各账户类型在各品种上的点差加价 (点数)，带生效时间；点差分成用
CREATE TABLE symbol_markup (
    id               SERIAL PRIMARY KEY,
    account_type_id  SMALLINT      NOT NULL REFERENCES account_type(id),
    base_symbol      TEXT          NOT NULL,
    markup_points    NUMERIC(12,2) NOT NULL,
    valid            tstzrange     NOT NULL,
    EXCLUDE USING gist (account_type_id WITH =, base_symbol WITH =, valid WITH &&)
);

CREATE TABLE fx_rate (
    base    CHAR(3)        NOT NULL,
    quote   CHAR(3)        NOT NULL,
    ts      timestamptz    NOT NULL,
    rate    NUMERIC(24,10) NOT NULL CHECK (rate > 0),
    source  TEXT           NOT NULL,
    PRIMARY KEY (base, quote, ts)
);
-- 取成交时间之前最近一条: WHERE base=? AND quote=? AND ts <= ? ORDER BY ts DESC LIMIT 1 (走主键)

-- ============================================================
-- 2. IB 关系
-- ============================================================

CREATE TABLE ib (
    id             BIGSERIAL PRIMARY KEY,
    user_id        BIGINT      NOT NULL UNIQUE REFERENCES crm_user(id),
    parent_ib_id   BIGINT      REFERENCES ib(id),        -- 当前上级；历史见 ib_parent_history
    referral_code  TEXT        NOT NULL UNIQUE,
    status         TEXT        NOT NULL DEFAULT 'ACTIVE'
                   CHECK (status IN ('ACTIVE', 'FROZEN', 'CLOSED')),
    created_at     timestamptz NOT NULL DEFAULT now(),
    CHECK (parent_ib_id IS NULL OR parent_ib_id <> id)
);

-- 当前树的闭包表 (含 depth 0 的自身行)
CREATE TABLE ib_closure (
    ancestor_id    BIGINT   NOT NULL REFERENCES ib(id),
    descendant_id  BIGINT   NOT NULL REFERENCES ib(id),
    depth          SMALLINT NOT NULL CHECK (depth >= 0),
    PRIMARY KEY (ancestor_id, descendant_id)
);
CREATE INDEX ON ib_closure (descendant_id, depth);

-- 上级变更历史；计算返佣时按成交时刻沿它往上走
CREATE TABLE ib_parent_history (
    id            BIGSERIAL PRIMARY KEY,
    ib_id         BIGINT    NOT NULL REFERENCES ib(id),
    parent_ib_id  BIGINT    REFERENCES ib(id),
    valid         tstzrange NOT NULL,
    changed_by    BIGINT,
    reason        TEXT,
    EXCLUDE USING gist (ib_id WITH =, valid WITH &&)
);

-- 交易账户 → 直属 IB 的历史
CREATE TABLE account_ib_binding (
    id          BIGSERIAL PRIMARY KEY,
    account_id  BIGINT    NOT NULL REFERENCES trading_account(id),
    ib_id       BIGINT    NOT NULL REFERENCES ib(id),
    valid       tstzrange NOT NULL,
    source      TEXT      NOT NULL,                      -- REFERRAL_LINK / ADMIN / TRANSFER
    changed_by  BIGINT,
    EXCLUDE USING gist (account_id WITH =, valid WITH &&)
);
CREATE INDEX ON account_ib_binding USING gist (ib_id, valid);

-- ============================================================
-- 3. 返佣方案
-- ============================================================

CREATE TABLE rebate_plan (
    id          SERIAL PRIMARY KEY,
    code        TEXT        NOT NULL UNIQUE,
    name        TEXT        NOT NULL,
    mode        TEXT        NOT NULL CHECK (mode IN ('DIFF', 'LEVEL')), -- 级差 / 按层固定
    max_levels  SMALLINT    NOT NULL DEFAULT 10,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- 发布后不可修改；改方案 = 发新版本
CREATE TABLE rebate_plan_version (
    id                 SERIAL PRIMARY KEY,
    plan_id            INT         NOT NULL REFERENCES rebate_plan(id),
    version            INT         NOT NULL,
    status             TEXT        NOT NULL DEFAULT 'DRAFT' CHECK (status IN ('DRAFT', 'PUBLISHED', 'RETIRED')),
    settle_delay       INTERVAL    NOT NULL DEFAULT '1 day', -- 冷静期
    published_at       timestamptz,
    published_by       BIGINT,
    approved_by        BIGINT,                              -- 双人复核
    note               TEXT,
    UNIQUE (plan_id, version)
);

CREATE TABLE rebate_rule (
    id                SERIAL PRIMARY KEY,
    plan_version_id   INT           NOT NULL REFERENCES rebate_plan_version(id),
    account_type_id   SMALLINT      REFERENCES account_type(id),   -- NULL = 全部账户类型
    symbol_group_id   SMALLINT      REFERENCES symbol_group(id),   -- 和 base_symbol 二选一或都空 (默认规则)
    base_symbol       TEXT,
    level             SMALLINT,                                   -- LEVEL 模式: 第几层 (1 = 直属)；DIFF 模式为 NULL
    rebate_type       TEXT          NOT NULL CHECK (rebate_type IN ('PER_LOT', 'SPREAD_SHARE', 'COMMISSION_SHARE')),
    value             NUMERIC(24,8) NOT NULL CHECK (value >= 0),   -- USD/手，或比例 (0~1)
    CHECK (NOT (symbol_group_id IS NOT NULL AND base_symbol IS NOT NULL)),
    CHECK (rebate_type = 'PER_LOT' OR value <= 1)
);
-- 同一版本内匹配键唯一 (NULL 视为相同)
CREATE UNIQUE INDEX rebate_rule_match_key ON rebate_rule (
    plan_version_id, COALESCE(account_type_id, 0), COALESCE(symbol_group_id, 0),
    COALESCE(base_symbol, ''), COALESCE(level, 0), rebate_type);

-- IB 用哪个方案版本；DIFF 模式下 rule 给出的是该 IB 自己的 "标准"，
-- 可以按 IB 用 standard_override 覆盖 (上级给下级设的标准)
CREATE TABLE ib_plan_assignment (
    id                 BIGSERIAL PRIMARY KEY,
    ib_id              BIGINT        NOT NULL REFERENCES ib(id),
    plan_version_id    INT           NOT NULL REFERENCES rebate_plan_version(id),
    standard_override  JSONB,        -- {"<rule_id>": "7.00", ...}；NULL = 用规则原值
    valid              tstzrange     NOT NULL,
    assigned_by        BIGINT,
    EXCLUDE USING gist (ib_id WITH =, valid WITH &&)
);

-- ============================================================
-- 4. 成交
-- ============================================================

CREATE TABLE trade_deal (
    server_id            SMALLINT      NOT NULL,
    deal_ticket          BIGINT        NOT NULL,
    deal_time_utc        timestamptz   NOT NULL,
    deal_time_server_ms  BIGINT        NOT NULL,           -- MT5 TimeMsc 原值，便于和 MT5 对数
    login                BIGINT        NOT NULL,
    account_id           BIGINT,                            -- trading_account.id (入库时解析)
    order_ticket         BIGINT,
    position_id          BIGINT,
    action               SMALLINT      NOT NULL,            -- 0 BUY, 1 SELL, >=2 非交易
    entry                SMALLINT      NOT NULL,            -- 0 IN, 1 OUT, 2 INOUT, 3 OUT_BY
    mt_symbol            TEXT          NOT NULL,
    base_symbol          TEXT,
    volume_lots          NUMERIC(20,8) NOT NULL,            -- VolumeExt / 1e8
    closed_lots          NUMERIC(20,8),                     -- 平仓手数 (INOUT 时只算平仓部分)
    contract_size        NUMERIC(20,8),
    price                NUMERIC(24,10) NOT NULL,
    profit               NUMERIC(24,8) NOT NULL DEFAULT 0,
    commission           NUMERIC(24,8) NOT NULL DEFAULT 0,
    fee                  NUMERIC(24,8) NOT NULL DEFAULT 0,
    storage              NUMERIC(24,8) NOT NULL DEFAULT 0,
    currency             CHAR(3)       NOT NULL,
    mt_group             TEXT          NOT NULL,            -- 成交时的 group
    reason               SMALLINT,
    dealer               BIGINT,
    comment              TEXT,
    external_id          TEXT,
    position_open_time   timestamptz,                       -- 平仓 deal: 持仓最早开仓时间
    open_price           NUMERIC(24,10),
    hold_seconds         INT,
    status               TEXT          NOT NULL DEFAULT 'ACTIVE'
                         CHECK (status IN ('ACTIVE', 'UPDATED', 'DELETED')),
    rebate_status        TEXT          NOT NULL DEFAULT 'NEW'
                         CHECK (rebate_status IN ('NEW', 'PROCESSED', 'SKIPPED', 'ERROR')),
    skip_reason          TEXT,                              -- NOT_TRADE / NOT_CLOSE / NO_IB / NO_RULE / INTERNAL ...
    source               TEXT          NOT NULL CHECK (source IN ('PUSH', 'RECONCILE', 'BACKFILL')),
    raw                  JSONB         NOT NULL,            -- MT5 原始字段
    ingested_at          timestamptz   NOT NULL DEFAULT now(),
    PRIMARY KEY (server_id, deal_ticket, deal_time_utc)
) PARTITION BY RANGE (deal_time_utc);

CREATE INDEX ON trade_deal (server_id, login, deal_time_utc);
CREATE INDEX ON trade_deal (server_id, position_id);
CREATE INDEX ON trade_deal (rebate_status) WHERE rebate_status IN ('NEW', 'ERROR');

-- 分区示例 (由定时任务提前一个月创建)
CREATE TABLE trade_deal_2026_12 PARTITION OF trade_deal
    FOR VALUES FROM ('2026-12-01') TO ('2027-01-01');

-- deal_ticket 在一台服务器上唯一，但分区表的唯一约束必须含分区键；
-- 用这张小表做跨分区去重 (Normalizer 先插它，ON CONFLICT 说明已入库)
CREATE TABLE trade_deal_key (
    server_id      SMALLINT    NOT NULL,
    deal_ticket    BIGINT      NOT NULL,
    deal_time_utc  timestamptz NOT NULL,
    PRIMARY KEY (server_id, deal_ticket)
);

CREATE TABLE deal_ingest_checkpoint (
    server_id         SMALLINT    PRIMARY KEY REFERENCES mt_server(id),
    last_deal_time    timestamptz NOT NULL,
    last_deal_ticket  BIGINT      NOT NULL,
    updated_at        timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE reconcile_report (
    id            BIGSERIAL PRIMARY KEY,
    kind          TEXT        NOT NULL,                     -- MT5_DEAL / DEAL_REBATE / REBATE_LEDGER / LEDGER / PAYOUT
    server_id     SMALLINT,
    window_from   timestamptz NOT NULL,
    window_to     timestamptz NOT NULL,
    expected      JSONB       NOT NULL,                     -- {"count":..,"lots":..,"commission":..}
    actual        JSONB       NOT NULL,
    diff          JSONB,
    ok            BOOLEAN     NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON reconcile_report (created_at) WHERE NOT ok;

-- ============================================================
-- 5. 返佣明细和风控
-- ============================================================

CREATE TABLE rebate_entry (
    id                  BIGSERIAL,
    server_id           SMALLINT      NOT NULL,
    deal_ticket         BIGINT        NOT NULL,
    deal_time_utc       timestamptz   NOT NULL,             -- 分区键
    account_id          BIGINT        NOT NULL,
    ib_id               BIGINT        NOT NULL,             -- 受益 IB
    level               SMALLINT      NOT NULL,             -- 1 = 直属
    entry_kind          TEXT          NOT NULL CHECK (entry_kind IN ('NORMAL', 'REVERSAL')),
    revision            INT           NOT NULL DEFAULT 1,   -- 每次重算 +1
    reverses_entry_id   BIGINT,                             -- REVERSAL 指向被冲正的行
    -- 计算依据 (快照)
    plan_version_id     INT,
    rule_id             INT,
    rebate_type         TEXT,
    rule_value          NUMERIC(24,8),
    standard_amount     NUMERIC(24,8),                      -- 该 IB 的标准 (级差模式)
    base_lots           NUMERIC(20,8)  NOT NULL,
    base_amount         NUMERIC(24,8),                      -- 点差/手续费分成的基数 (账户币种)
    fx_rate             NUMERIC(24,10),
    chain_snapshot      JSONB          NOT NULL,            -- [{"ib_id":..,"level":1}, ...] 成交时刻的整条链
    -- 金额 (USD)；REVERSAL 行为负数
    gross_amount        NUMERIC(24,8)  NOT NULL,            -- 上限削减前
    capped_amount       NUMERIC(24,8)  NOT NULL DEFAULT 0,  -- 被总额上限削掉的部分
    amount              NUMERIC(24,8)  NOT NULL,            -- 实际入账
    currency            CHAR(3)        NOT NULL DEFAULT 'USD',
    -- 状态
    status              TEXT           NOT NULL
                        CHECK (status IN ('PENDING', 'FROZEN', 'REJECTED', 'CONFIRMED', 'REVERSED')),
    status_reason       TEXT,
    risk_rule_version   INT,
    settle_after        timestamptz,                        -- 冷静期满的时间
    settlement_batch_id BIGINT,
    journal_id          BIGINT,                             -- 入账凭证
    created_at          timestamptz    NOT NULL DEFAULT now(),
    updated_at          timestamptz    NOT NULL DEFAULT now(),
    PRIMARY KEY (id, deal_time_utc),
    UNIQUE (server_id, deal_ticket, ib_id, entry_kind, revision, deal_time_utc)
) PARTITION BY RANGE (deal_time_utc);

CREATE INDEX ON rebate_entry (ib_id, deal_time_utc);
CREATE INDEX ON rebate_entry (status, settle_after) WHERE status = 'PENDING';
CREATE INDEX ON rebate_entry (server_id, deal_ticket);

CREATE TABLE rebate_entry_2026_12 PARTITION OF rebate_entry
    FOR VALUES FROM ('2026-12-01') TO ('2027-01-01');

-- IB 后台报表用的预聚合 (由引擎或定时任务累加)
CREATE TABLE ib_daily_stat (
    ib_id            BIGINT        NOT NULL,
    stat_date        DATE          NOT NULL,                -- 按结算时区
    symbol_group_id  SMALLINT      NOT NULL DEFAULT 0,
    level            SMALLINT      NOT NULL,
    lots             NUMERIC(20,8) NOT NULL DEFAULT 0,
    deals            INT           NOT NULL DEFAULT 0,
    rebate_amount    NUMERIC(24,8) NOT NULL DEFAULT 0,
    PRIMARY KEY (ib_id, stat_date, symbol_group_id, level)
);

CREATE TABLE risk_rule (
    id         SERIAL PRIMARY KEY,
    code       TEXT        NOT NULL,                        -- MIN_HOLD / MIN_MOVE / SELF_TRADE / HEDGE_PAIR ...
    version    INT         NOT NULL,
    scope      JSONB       NOT NULL DEFAULT '{}',           -- {"account_type": [...], "ib_ids": [...]}
    params     JSONB       NOT NULL,                        -- {"min_hold_seconds": 60}
    action     TEXT        NOT NULL CHECK (action IN ('REJECT', 'HOLD', 'FLAG')),
    enabled    BOOLEAN     NOT NULL DEFAULT true,
    valid      tstzrange   NOT NULL,
    UNIQUE (code, version)
);

CREATE TABLE risk_flag (
    id            BIGSERIAL PRIMARY KEY,
    rule_id       INT         NOT NULL REFERENCES risk_rule(id),
    subject_type  TEXT        NOT NULL CHECK (subject_type IN ('DEAL', 'ACCOUNT', 'IB')),
    subject_ref   TEXT        NOT NULL,                     -- 'LIVE-01:8812345' / account_id / ib_id
    evidence      JSONB       NOT NULL,
    status        TEXT        NOT NULL DEFAULT 'OPEN'
                  CHECK (status IN ('OPEN', 'RELEASED', 'CONFIRMED')),
    reviewed_by   BIGINT,
    reviewed_at   timestamptz,
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON risk_flag (status, created_at);

-- ============================================================
-- 6. 账本 (复式记账)
-- ============================================================

CREATE TABLE ledger_account (
    id          BIGSERIAL PRIMARY KEY,
    owner_type  TEXT          NOT NULL CHECK (owner_type IN ('IB', 'PLATFORM')),
    owner_id    BIGINT        NOT NULL DEFAULT 0,           -- ib.id；平台为 0
    kind        TEXT          NOT NULL,                     -- PENDING / AVAILABLE / FROZEN / REBATE_EXPENSE / PAYOUT_CLEARING / ROUNDING / RECEIVABLE_IB
    currency    CHAR(3)       NOT NULL DEFAULT 'USD',
    balance     NUMERIC(24,8) NOT NULL DEFAULT 0,           -- 缓存，可由分录重建
    version     BIGINT        NOT NULL DEFAULT 0,           -- 乐观锁
    UNIQUE (owner_type, owner_id, kind, currency)
);

CREATE TABLE ledger_journal (
    id               BIGSERIAL PRIMARY KEY,
    biz_type         TEXT        NOT NULL,                  -- REBATE / REBATE_REVERSAL / SETTLE / FREEZE / RELEASE / PAYOUT / PAYOUT_FAIL / ADJUST
    biz_ref          TEXT        NOT NULL,                  -- 业务单号
    idempotency_key  TEXT        NOT NULL UNIQUE,           -- 'rebate:123' / 'settle:45:678'
    memo             TEXT,
    created_by       BIGINT,
    created_at       timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ledger_posting (
    id          BIGSERIAL PRIMARY KEY,
    journal_id  BIGINT        NOT NULL REFERENCES ledger_journal(id),
    account_id  BIGINT        NOT NULL REFERENCES ledger_account(id),
    debit       NUMERIC(24,8) NOT NULL DEFAULT 0 CHECK (debit >= 0),
    credit      NUMERIC(24,8) NOT NULL DEFAULT 0 CHECK (credit >= 0),
    created_at  timestamptz   NOT NULL DEFAULT now(),
    CHECK ((debit = 0) <> (credit = 0))                     -- 每行只有借或贷
);
CREATE INDEX ON ledger_posting (journal_id);
CREATE INDEX ON ledger_posting (account_id, created_at);

-- 提交时校验每张凭证借贷平衡
CREATE FUNCTION ledger_check_balanced() RETURNS trigger AS $$
DECLARE d NUMERIC; c NUMERIC;
BEGIN
    SELECT COALESCE(SUM(debit), 0), COALESCE(SUM(credit), 0) INTO d, c
      FROM ledger_posting WHERE journal_id = NEW.journal_id;
    IF d <> c THEN
        RAISE EXCEPTION 'journal % unbalanced: debit % credit %', NEW.journal_id, d, c;
    END IF;
    RETURN NULL;
END $$ LANGUAGE plpgsql;

CREATE CONSTRAINT TRIGGER ledger_posting_balanced
    AFTER INSERT ON ledger_posting
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_balanced();

-- 分录只追加
CREATE FUNCTION forbid_update_delete() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER ledger_posting_append_only
    BEFORE UPDATE OR DELETE ON ledger_posting
    FOR EACH ROW EXECUTE FUNCTION forbid_update_delete();

-- ============================================================
-- 7. 结算和出金
-- ============================================================

CREATE TABLE settlement_batch (
    id            BIGSERIAL PRIMARY KEY,
    period_from   timestamptz NOT NULL,
    period_to     timestamptz NOT NULL,
    time_zone     TEXT        NOT NULL,                     -- 结算口径用的时区
    status        TEXT        NOT NULL DEFAULT 'RUNNING' CHECK (status IN ('RUNNING', 'DONE', 'FAILED')),
    entry_count   BIGINT      NOT NULL DEFAULT 0,
    total_amount  NUMERIC(24,8) NOT NULL DEFAULT 0,
    started_at    timestamptz NOT NULL DEFAULT now(),
    finished_at   timestamptz,
    UNIQUE (period_from, period_to)
);

CREATE TABLE settlement_item (
    id             BIGSERIAL PRIMARY KEY,
    batch_id       BIGINT        NOT NULL REFERENCES settlement_batch(id),
    ib_id          BIGINT        NOT NULL REFERENCES ib(id),
    entry_count    INT           NOT NULL,
    lots           NUMERIC(20,8) NOT NULL,
    amount_raw     NUMERIC(24,8) NOT NULL,                  -- 明细合计 (8 位)
    amount         NUMERIC(24,2) NOT NULL,                  -- 舍入后入可提现
    rounding_diff  NUMERIC(24,8) NOT NULL,                  -- 进 PLATFORM:ROUNDING
    journal_id     BIGINT        REFERENCES ledger_journal(id),
    status         TEXT          NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'DONE')),
    UNIQUE (batch_id, ib_id)
);

CREATE TABLE payout (
    id               BIGSERIAL PRIMARY KEY,
    ib_id            BIGINT        NOT NULL REFERENCES ib(id),
    method           TEXT          NOT NULL CHECK (method IN ('MT5_TRANSFER', 'BANK', 'CRYPTO')),
    amount           NUMERIC(24,2) NOT NULL CHECK (amount > 0),
    currency         CHAR(3)       NOT NULL DEFAULT 'USD',
    target_account_id BIGINT       REFERENCES trading_account(id), -- MT5_TRANSFER: 必须是 IB 本人的账户
    target_detail    JSONB,                                 -- 银行/钱包信息 (脱敏引用，不存明文)
    status           TEXT          NOT NULL DEFAULT 'REQUESTED'
                     CHECK (status IN ('REQUESTED', 'APPROVED', 'PROCESSING', 'SUCCEEDED', 'FAILED', 'REJECTED')),
    idempotency_key  TEXT          NOT NULL UNIQUE,
    external_ref     TEXT,                                  -- MT5 balance deal ticket / 通道流水号
    mt5_comment      TEXT,                                  -- 'IB-PAYOUT-{id}'，用于入金幂等核对
    hold_journal_id  BIGINT        REFERENCES ledger_journal(id), -- 申请时冻结
    final_journal_id BIGINT        REFERENCES ledger_journal(id),
    approved_by      BIGINT,
    approved_by_2    BIGINT,                                -- 大额双人审批
    fail_reason      TEXT,
    attempts         INT           NOT NULL DEFAULT 0,
    created_at       timestamptz   NOT NULL DEFAULT now(),
    updated_at       timestamptz   NOT NULL DEFAULT now()
);
CREATE INDEX ON payout (ib_id, created_at);
CREATE INDEX ON payout (status) WHERE status IN ('APPROVED', 'PROCESSING');

-- ============================================================
-- 8. 重算、发件箱、审计
-- ============================================================

CREATE TABLE recalc_job (
    id           BIGSERIAL PRIMARY KEY,
    scope        JSONB       NOT NULL,                      -- {"from":..,"to":..,"ib_subtree":..,"accounts":[..]}
    reason       TEXT        NOT NULL,
    status       TEXT        NOT NULL DEFAULT 'DRAFT'
                 CHECK (status IN ('DRAFT', 'DRY_RUN_DONE', 'APPROVED', 'RUNNING', 'DONE', 'FAILED')),
    dry_run      JSONB,                                     -- 按 IB 的新旧差额
    progress     JSONB,                                     -- 断点续跑的位置
    created_by   BIGINT      NOT NULL,
    approved_by  BIGINT,
    created_at   timestamptz NOT NULL DEFAULT now(),
    finished_at  timestamptz
);

CREATE TABLE outbox_event (
    id            BIGSERIAL PRIMARY KEY,
    topic         TEXT        NOT NULL,
    key           TEXT        NOT NULL,
    payload       JSONB       NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    published_at  timestamptz
);
CREATE INDEX ON outbox_event (id) WHERE published_at IS NULL;

CREATE TABLE audit_log (
    id           BIGSERIAL PRIMARY KEY,
    actor_id     BIGINT,
    actor_type   TEXT        NOT NULL,                      -- ADMIN / IB / SYSTEM
    action       TEXT        NOT NULL,                      -- IB_PARENT_CHANGE / PLAN_PUBLISH / PAYOUT_APPROVE ...
    object_type  TEXT        NOT NULL,
    object_id    TEXT        NOT NULL,
    before       JSONB,
    after        JSONB,
    ip           INET,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON audit_log (object_type, object_id, created_at);
