-- GTS 持久化建表补丁（第四世代 GTS，/pokemondpds/）
--
-- 来源：从 schema.sql 末尾截取的 GTS 段。内容与 database/schema.go 里的
-- gtsSchema 常量一致（那条常量是程序启动时自动建表用的，两处必须同步）。
-- schema.sql 的 GTS 段有改动时，用下面这条命令重新生成本文件：
--   sed -n '/^-- Name: gts_records/,$p' schema.sql > schema_gts.sql
--
-- 4 张表 + 4 个索引，全部 IF NOT EXISTS，可以反复执行；
-- 这段里没有任何 ALTER ... ADD COLUMN，所以不存在"表已存在但缺列"的问题。
--
-- 用法：
--   psql -h <host> -U <user> -d <db> -v ON_ERROR_STOP=1 -f schema_gts.sql
--

--
-- Name: gts_records; Type: TABLE; Schema: public; Owner: wiilink
--
-- 第四世代 GTS (/pokemondpds/) 的一只寄放记录，每个 pid 至多一行。
--
-- data 是协议原文 292 字节，是单一事实来源；species/gender/level/... 只是
-- 从它派生出来的查询投影，写路径必须用同一个 Encode 结果同时写两者。
-- deposited_at_gts / exchanged_at_gts 存的是 GTS 编码的 uint64 原始值，
-- 不用 timestamptz：last_search 的判断原样就是 "deposited_at_gts <= $n"，
-- 存成时间类型会因为秒精度和时区往返把边界判断弄坏。
--

CREATE TABLE IF NOT EXISTS public.gts_records (
    owner_pid bigint NOT NULL PRIMARY KEY,
    data bytea NOT NULL CHECK (OCTET_LENGTH(data) = 292),

    species smallint NOT NULL,
    gender smallint NOT NULL,
    level smallint NOT NULL CHECK (level BETWEEN 1 AND 100),
    requested_species smallint NOT NULL,
    trainer_country smallint NOT NULL DEFAULT 0,

    deposited_at_gts bigint NOT NULL DEFAULT 0,
    exchanged_at_gts bigint NOT NULL DEFAULT 0,

    is_exchanged boolean NOT NULL DEFAULT false,

    -- 交换握手期的占位：exchange.asp 写入，exchange_finish.asp 消费，
    -- 超时由清理任务按 reserved_at 回收。跨请求不能靠 FOR UPDATE。
    reserved_by bigint,
    reserved_at timestamp without time zone,

    version integer NOT NULL DEFAULT 1,
    deposited_at timestamp without time zone NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp without time zone NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 搜索只关心在架的记录，partial index 直接给出
-- "WHERE species = $1 AND NOT is_exchanged ORDER BY deposited_at_gts DESC"。
CREATE INDEX IF NOT EXISTS gts_records_search_idx
    ON public.gts_records (species, deposited_at_gts DESC)
    WHERE NOT is_exchanged;

-- 租约回收扫描用。
CREATE INDEX IF NOT EXISTS gts_records_reserved_idx
    ON public.gts_records (reserved_at)
    WHERE reserved_by IS NOT NULL;

--
-- Name: gts_pending; Type: TABLE; Schema: public; Owner: wiilink
--
-- post.asp / exchange.asp 与它们的 _finish 之间的中间态。
-- 这一对请求之间隔着一次存档，所以必须落盘：进程重启后要能把已经对客户端
-- 承诺过的操作前滚（roll forward），而不是让玩家的宝可梦凭空消失或被复制。
-- 消费方式固定为 DELETE ... RETURNING，一条语句实现"取走即消费"，天然幂等。
--

CREATE TABLE IF NOT EXISTS public.gts_pending (
    pid bigint NOT NULL PRIMARY KEY,
    kind character varying NOT NULL CHECK (kind IN ('post', 'exchange')),
    payload bytea NOT NULL,
    target_pid bigint NOT NULL DEFAULT 0,
    created_at timestamp without time zone NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS gts_pending_created_idx
    ON public.gts_pending (created_at);

--
-- Name: gts_last_search; Type: TABLE; Schema: public; Owner: wiilink
--
-- 玩家最近一次搜索的时间。exchange.asp 用它判断玩家看到的列表是否过期。
-- 单独一张表而不是挂在 gts_records 上：没寄放记录的人一样会搜索。
-- 和 records 一样存 GTS 编码的 uint64，保证 "deposited_at_gts > last_search"
-- 这个比较跟内存实现逐字节等价。
--

CREATE TABLE IF NOT EXISTS public.gts_last_search (
    pid bigint NOT NULL PRIMARY KEY,
    searched_at_gts bigint NOT NULL,
    searched_at timestamp without time zone NOT NULL DEFAULT CURRENT_TIMESTAMP
);

--
-- Name: gts_trade_log; Type: TABLE; Schema: public; Owner: wiilink
--
-- 成功交换的流水，只追加不修改，用于事后追溯与纠纷处理。
--

CREATE TABLE IF NOT EXISTS public.gts_trade_log (
    id bigserial PRIMARY KEY,
    initiator_pid bigint NOT NULL,
    target_pid bigint NOT NULL,
    species smallint NOT NULL,
    requested_species smallint NOT NULL,
    pokemon_data bytea,
    created_at timestamp without time zone NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS gts_trade_log_participants_idx
    ON public.gts_trade_log (initiator_pid, target_pid);
