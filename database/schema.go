package database

func (c *Connection) UpdateTables() {
	_, _ = c.pool.Exec(c.ctx, `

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
		ADD IF NOT EXISTS open_host boolean DEFAULT false,
		ADD IF NOT EXISTS allow_default_keys boolean DEFAULT false;
	`)

	_, _ = c.pool.Exec(c.ctx, `

	DO $$ 
	BEGIN
    	IF (SELECT data_type FROM information_schema.columns WHERE table_name='users' AND column_name='ng_device_id') != 'ARRAY' THEN
        	ALTER TABLE public.users
            	ALTER COLUMN ng_device_id TYPE bigint[] using array[ng_device_id];
    	END IF;
	END $$;

	`)

	_, _ = c.pool.Exec(c.ctx, `

	ALTER TABLE ONLY public.mario_kart_wii_sake
        ADD IF NOT EXISTS id serial PRIMARY KEY,
		ADD IF NOT EXISTS upload_time timestamp without time zone;
	
	`)

	// 第四世代 GTS 的持久化表。建表语句与仓库根目录 schema.sql 保持一致：
	// schema.sql 只覆盖全新部署，已有的库靠这里补上。
	_, _ = c.pool.Exec(c.ctx, gtsSchema)
}

// gtsSchema 是 GTS 相关的建表语句，全部带 IF NOT EXISTS，可以反复执行。
const gtsSchema = `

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

    reserved_by bigint,
    reserved_at timestamp without time zone,

    version integer NOT NULL DEFAULT 1,
    deposited_at timestamp without time zone NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp without time zone NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS gts_records_search_idx
    ON public.gts_records (species, deposited_at_gts DESC)
    WHERE NOT is_exchanged;

CREATE INDEX IF NOT EXISTS gts_records_reserved_idx
    ON public.gts_records (reserved_at)
    WHERE reserved_by IS NOT NULL;

CREATE TABLE IF NOT EXISTS public.gts_pending (
    pid bigint NOT NULL PRIMARY KEY,
    kind character varying NOT NULL CHECK (kind IN ('post', 'exchange')),
    payload bytea NOT NULL,
    target_pid bigint NOT NULL DEFAULT 0,
    created_at timestamp without time zone NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS gts_pending_created_idx
    ON public.gts_pending (created_at);

CREATE TABLE IF NOT EXISTS public.gts_last_search (
    pid bigint NOT NULL PRIMARY KEY,
    searched_at_gts bigint NOT NULL,
    searched_at timestamp without time zone NOT NULL DEFAULT CURRENT_TIMESTAMP
);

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

`
