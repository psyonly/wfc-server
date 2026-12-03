--
-- PostgreSQL database dump
--

-- Dumped from database version 14.9 (Ubuntu 14.9-0ubuntu0.22.04.1)
-- Dumped by pg_dump version 14.9 (Homebrew)

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: users; Type: TABLE; Schema: public; Owner: wiilink
--

CREATE TABLE IF NOT EXISTS public.users (
    profile_id bigint NOT NULL,
    user_id bigint NOT NULL,
    gsbrcd character varying NOT NULL,
    password character varying NOT NULL,
    ng_device_id bigint,
    email character varying NOT NULL,
    unique_nick character varying NOT NULL,
    firstname character varying,
    lastname character varying DEFAULT ''::character varying
);


ALTER TABLE ONLY public.users
    ADD IF NOT EXISTS last_ip_address character varying DEFAULT ''::character varying,
    ADD IF NOT EXISTS last_ingamesn character varying DEFAULT ''::character varying,
    ADD IF NOT EXISTS has_ban boolean DEFAULT false,
    ADD IF NOT EXISTS ban_issued timestamp without time zone,
    ADD IF NOT EXISTS ban_expires timestamp without time zone,
    ADD IF NOT EXISTS ban_reason character varying,
    ADD IF NOT EXISTS ban_reason_hidden character varying,
    ADD IF NOT EXISTS ban_moderator character varying,
    ADD IF NOT EXISTS ban_tos boolean,
	ADD IF NOT EXISTS open_host boolean DEFAULT false;

--
-- Change ng_device_id from bigint to bigint[]
--
DO $$ 
BEGIN
    IF (SELECT data_type FROM information_schema.columns WHERE table_name='users' AND column_name='ng_device_id') != 'ARRAY' THEN
        ALTER TABLE public.users
            ALTER COLUMN ng_device_id TYPE bigint[] using array[ng_device_id];
    END IF;
END $$;

ALTER TABLE public.users OWNER TO wiilink;

--
-- Name: sake_records; Type: TABLE; Schema: public; Owner: wiilink
--

CREATE TABLE IF NOT EXISTS public.sake_records (
    game_id integer NOT NULL,
    table_id character varying NOT NULL,
    record_id integer NOT NULL DEFAULT (random() * 2147483647)::integer,
    owner_id integer NOT NULL,
    fields jsonb NOT NULL CHECK (jsonb_typeof(fields) = 'object' AND jsonb_array_length(jsonb_path_query_array(fields, '$.keyvalue().key')) <= 64),
    create_time timestamp without time zone DEFAULT CURRENT_TIMESTAMP,
    update_time timestamp without time zone DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT one_sake_record_constraint UNIQUE (game_id, table_id, record_id)
);

--
-- Name: mario_kart_wii_sake; Type: TABLE; Schema: public; Owner: wiilink
--

CREATE TABLE IF NOT EXISTS public.mario_kart_wii_sake (
    regionid smallint NOT NULL CHECK (regionid >= 1 AND regionid <= 7),
    courseid smallint NOT NULL CHECK (courseid >= 0 AND courseid <= 32767),
    score integer NOT NULL CHECK (score > 0 AND score < 360000),
    pid integer NOT NULL CHECK (pid > 0),
    playerinfo varchar(108) NOT NULL CHECK (LENGTH(playerinfo) = 108),
    ghost bytea CHECK (ghost IS NULL OR (OCTET_LENGTH(ghost) BETWEEN 148 AND 10240)),

    CONSTRAINT one_time_per_course_constraint UNIQUE (courseid, pid)
);


ALTER TABLE ONLY public.mario_kart_wii_sake
    ADD IF NOT EXISTS id serial PRIMARY KEY,
    ADD IF NOT EXISTS upload_time timestamp without time zone;


ALTER TABLE public.mario_kart_wii_sake OWNER TO wiilink;

--
-- Name: gamestats_public_data; Type: TABLE; Schema: public; Owner: wiilink
--

CREATE TABLE IF NOT EXISTS public.gamestats_public_data (
    profile_id bigint NOT NULL,
    dindex character varying NOT NULL,
    ptype character varying NOT NULL,
    pdata character varying NOT NULL,
    modified_time timestamp without time zone NOT NULL,

    CONSTRAINT one_pdata_constraint UNIQUE (profile_id, dindex, ptype)
);

--
-- Name: users_profile_id_seq; Type: SEQUENCE; Schema: public; Owner: wiilink
--

CREATE SEQUENCE IF NOT EXISTS public.users_profile_id_seq
    AS integer
    START WITH 1000000000
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


ALTER TABLE public.users_profile_id_seq OWNER TO wiilink;

--
-- Name: users_profile_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: wiilink
--

ALTER SEQUENCE public.users_profile_id_seq OWNED BY public.users.profile_id;

--
-- Name: users profile_id; Type: DEFAULT; Schema: public; Owner: wiilink
--

ALTER TABLE ONLY public.users ALTER COLUMN profile_id SET DEFAULT nextval('public.users_profile_id_seq'::regclass);

--
-- Name: users users_pkey; Type: CONSTRAINT; Schema: public; Owner: wiilink
--

ALTER TABLE ONLY public.users
    ADD CONSTRAINT users_pkey PRIMARY KEY (profile_id);

--
-- Name: events; Type: TABLE; Schema: public; Owner: wiilink
--

CREATE TABLE IF NOT EXISTS public.events (
    id serial PRIMARY KEY,
    event_type character varying NOT NULL,
    event_data jsonb NOT NULL,
    event_time timestamp without time zone DEFAULT CURRENT_TIMESTAMP
);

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

--
-- PostgreSQL database dump complete
--

