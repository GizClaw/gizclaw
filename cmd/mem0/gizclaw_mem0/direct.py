"""Durable, resumable direct observations over the official Mem0 SDK.

The reservation is committed before vector writes. Each candidate is reconciled
by an exact metadata filter, including after an SDK error or lost HTTP reply.
This deliberately does not promise an atomic transaction across Mem0 writes.
"""

import hashlib
import json
import sqlite3
import threading
from contextlib import closing, contextmanager
from pathlib import Path

import psycopg
from psycopg import sql
from psycopg_pool import ConnectionPool
from fastapi import HTTPException

OBSERVATION = "gizclaw.observation_id"
DIGEST = "gizclaw.observation_digest"
INDEX = "gizclaw.fact_index"
_ALLOWED_ROUTING_FIELDS = frozenset({"user_id", "agent_id", "run_id"})
_DDL_LOCK_KEY = 0x47697A4D656D30
_MAX_POOL_CONNECTIONS = 16
_table = "gizclaw_direct_observations"
_ddl = f"""CREATE TABLE IF NOT EXISTS {_table} (
    collection TEXT NOT NULL, routing TEXT NOT NULL, observation TEXT NOT NULL,
    digest TEXT NOT NULL, result_ids TEXT,
    PRIMARY KEY (collection, routing, observation))"""
_pg_direct_indexes = (
    f"""CREATE INDEX IF NOT EXISTS {_table}_col_user_idx
        ON {_table} (collection, ((routing::jsonb) ->> 'user_id'))""",
    f"""CREATE INDEX IF NOT EXISTS {_table}_routing_gin_idx
        ON {_table} USING gin ((routing::jsonb) jsonb_path_ops)""",
)
_pg_pool_lock = threading.Lock()
_pg_pools: dict[str, ConnectionPool] = {}
_pg_schema_ready: set[tuple[str, str]] = set()


def _canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False)


def _index_name(collection: str, suffix: str) -> str:
    candidate = f"{collection}_{suffix}"
    if len(candidate) <= 63:
        return candidate
    digest = hashlib.sha256(candidate.encode()).hexdigest()[:12]
    prefix_limit = 63 - len(suffix) - len(digest) - 2
    return f"{collection[:prefix_limit]}_{digest}_{suffix}"


def _release_advisory_locks(db, cursor, keys) -> None:
    if not keys or db.closed:
        return
    try:
        for key in reversed(keys):
            cursor.execute("SELECT pg_advisory_unlock(%s)", (key,))
    except Exception:
        # Never return a connection with an unreleased session lock to the pool.
        try:
            db.close()
        except Exception:
            # Preserve the original unlock failure after best-effort close.
            pass
        raise


def _pg_pool(dsn: str) -> ConnectionPool:
    with _pg_pool_lock:
        pool = _pg_pools.get(dsn)
        if pool is None:
            # This pool boundary is independent of Mem0's vector pool: holding a
            # coordinator connection cannot consume the connections SDK writes need.
            pool = ConnectionPool(
                conninfo=dsn,
                min_size=0,
                max_size=_MAX_POOL_CONNECTIONS,
                kwargs={"autocommit": True},
                open=True,
            )
            _pg_pools[dsn] = pool
        return pool


def _ensure_direct_table_pg(db, dsn: str) -> None:
    with _pg_pool_lock:
        if (dsn, "") in _pg_schema_ready:
            return
    with db.cursor() as cursor:
        cursor.execute("SELECT pg_advisory_lock(%s)", (_DDL_LOCK_KEY,))
        try:
            cursor.execute(_ddl)
            for statement in _pg_direct_indexes:
                cursor.execute(statement)
        finally:
            _release_advisory_locks(db, cursor, (_DDL_LOCK_KEY,))
    with _pg_pool_lock:
        _pg_schema_ready.add((dsn, ""))


def prepare_pgvector(memory) -> None:
    """Ensure direct observation and pgvector entity-filter indexes exist once at startup."""
    vector_store = getattr(getattr(memory, "config", None), "vector_store", None)
    if getattr(vector_store, "provider", None) != "pgvector":
        return
    vs_config = getattr(vector_store, "config", None)
    dsn = getattr(vs_config, "connection_string", None)
    collection = getattr(vs_config, "collection_name", None)
    if not isinstance(dsn, str) or not dsn or not isinstance(collection, str) or not collection:
        return
    with _pg_pool(dsn).connection() as db:
        _ensure_direct_table_pg(db, dsn)
        with _pg_pool_lock:
            if (dsn, collection) in _pg_schema_ready:
                return
        with db.cursor() as cursor:
            cursor.execute("SELECT pg_advisory_lock(%s)", (_DDL_LOCK_KEY,))
            try:
                table_id = sql.Identifier(collection)
                cursor.execute(
                    sql.SQL("CREATE INDEX IF NOT EXISTS {} ON {} ((payload ->> 'user_id'))").format(
                        sql.Identifier(_index_name(collection, "user_id_idx")),
                        table_id,
                    )
                )
                for field in ("agent_id", "run_id"):
                    cursor.execute(
                        sql.SQL(
                            "CREATE INDEX IF NOT EXISTS {} ON {} ((payload ->> {})) WHERE payload ? {}"
                        ).format(
                            sql.Identifier(_index_name(collection, f"{field}_idx")),
                            table_id,
                            sql.Literal(field),
                            sql.Literal(field),
                        )
                    )
            finally:
                _release_advisory_locks(db, cursor, (_DDL_LOCK_KEY,))
        with _pg_pool_lock:
            _pg_schema_ready.add((dsn, collection))


def close() -> None:
    """Close cached PostgreSQL coordinator pools owned by this module."""
    with _pg_pool_lock:
        pools = list(_pg_pools.values())
        _pg_pools.clear()
        _pg_schema_ready.clear()
    for pool in pools:
        pool.close()


@contextmanager
def _database(memory, routing):
    config = memory.config.vector_store
    collection = config.config.collection_name
    if config.provider == "pgvector":
        dsn = config.config.connection_string
        with _pg_pool(dsn).connection() as db:
            _ensure_direct_table_pg(db, dsn)
            with db.cursor() as cursor:
                keys = []
                try:
                    for field, value in sorted(routing.items()):
                        key = int.from_bytes(hashlib.sha256(_canonical([collection, field, value]).encode()).digest()[:8], signed=True)
                        cursor.execute("SELECT pg_advisory_lock(%s)", (key,))
                        keys.append(key)
                    yield db, collection, "%s"
                finally:
                    _release_advisory_locks(db, cursor, keys)
    else:
        # Embedded Qdrant has one process owner and the service already holds
        # its memory lock. Keep the reservation beside durable Mem0 history.
        path = Path(memory.config.history_db_path).with_suffix(".observations.db")
        path.parent.mkdir(parents=True, exist_ok=True)
        with closing(sqlite3.connect(path)) as db:
            with _sqlite_cursor(db) as cursor:
                cursor.execute(_ddl)
            yield db, collection, "?"


def _find(memory, routing, observation, index):
    records = memory.vector_store.list(filters={**routing, OBSERVATION: observation, INDEX: index}, top_k=2)
    # The two supported native vector stores return [records, cursor?].
    entries = records[0]
    if len(entries) > 1:
        raise HTTPException(502, "Mem0 direct candidate has duplicate records")
    return memory.get(entries[0].id) if entries else None


def _adopt_legacy(memory, request, routing):
    records = memory.vector_store.list(filters={**routing, OBSERVATION: request.observation_id}, top_k=2)[0]
    if not records:
        return
    # Before keyed batches, the Go adapter persisted one fact with the same
    # canonical digest but no index or reservation. Reconcile it across upgrade.
    if len(records) != 1 or len(request.messages) != 1 or records[0].payload.get(DIGEST) != request.observation_digest:
        raise HTTPException(409, "Observation already exists with a different payload")
    if INDEX not in records[0].payload:
        memory.vector_store.update(vector_id=records[0].id, payload={**records[0].payload, INDEX: 0})


def observe(memory, request, routing):
    payload = request.model_dump(exclude_none=True)
    digest = hashlib.sha256(_canonical(payload).encode()).hexdigest()
    route = _canonical(routing)
    with _database(memory, routing) as (db, collection, parameter):
        params = (collection, route, request.observation_id)
        with _cursor(db) as cursor:
            cursor.execute(f"SELECT digest, result_ids FROM {_table} WHERE collection={parameter} AND routing={parameter} AND observation={parameter}", params)
            saved = cursor.fetchone()
            if saved and saved[0] != digest:
                raise HTTPException(409, "Observation payload changed")
            if not saved:
                _adopt_legacy(memory, request, routing)
                cursor.execute(f"INSERT INTO {_table} (collection,routing,observation,digest) VALUES ({','.join([parameter]*4)})", (*params, digest))
                db.commit()
        completed_ids = json.loads(saved[1]) if saved and saved[1] is not None else None
        results = []
        for index, message in enumerate(request.messages):
            metadata = {**(request.metadata or {}), **(message.metadata or {}),
                        OBSERVATION: request.observation_id, DIGEST: request.observation_digest, INDEX: index}
            record = memory.get(completed_ids[index]) if completed_ids is not None else _find(memory, routing, request.observation_id, index)
            if record is None:
                if completed_ids is not None:
                    raise HTTPException(409, "A completed observation fact was deleted")
                # The official SDK gives each call its own metadata and history.
                # If it raises after persistence, the next retry finds this item.
                memory.add(messages=[message.model_dump(exclude={"metadata"}, exclude_none=True)],
                           metadata=metadata, infer=False, **routing)
                record = _find(memory, routing, request.observation_id, index)
            if not isinstance(record, dict) or record.get("memory") != message.content or any(
                record.get(key) != value for key, value in routing.items()
            ) or any(
                record.get("metadata", {}).get(key) != value for key, value in metadata.items()
            ):
                raise HTTPException(502, "Mem0 direct candidate was not persisted completely")
            results.append(record)
        if completed_ids is None:
            with _cursor(db) as cursor:
                cursor.execute(f"UPDATE {_table} SET result_ids={parameter} WHERE collection={parameter} AND routing={parameter} AND observation={parameter}",
                               (_canonical([record["id"] for record in results]), *params))
            db.commit()
        return {"results": results}


@contextmanager
def _sqlite_cursor(db):
    cursor = db.cursor()
    try:
        yield cursor
    finally:
        cursor.close()


def _cursor(db):
    return db.cursor() if isinstance(db, psycopg.Connection) else _sqlite_cursor(db)


def _delete_reservations_pg(cursor, collection: str, routing: dict[str, str]) -> None:
    route_json = _canonical(routing)
    if "user_id" in routing:
        cursor.execute(
            f"DELETE FROM {_table} "
            "WHERE collection = %s "
            "AND ((routing::jsonb) ->> 'user_id') = %s "
            "AND (routing::jsonb) @> %s::jsonb",
            (collection, routing["user_id"], route_json),
        )
    else:
        cursor.execute(
            f"DELETE FROM {_table} "
            "WHERE collection = %s AND (routing::jsonb) @> %s::jsonb",
            (collection, route_json),
        )


def _delete_reservations_sqlite(cursor, collection: str, routing: dict[str, str]) -> None:
    fields = sorted(routing)
    predicates = " AND ".join(f"json_extract(routing, '$.{field}') = ?" for field in fields)
    cursor.execute(
        f"DELETE FROM {_table} WHERE collection = ? AND {predicates}",
        (collection, *(routing[field] for field in fields)),
    )


@contextmanager
def purge(memory, routing):
    if not routing or any(field not in _ALLOWED_ROUTING_FIELDS for field in routing):
        raise ValueError("direct purge requires valid routing fields")
    with _database(memory, routing) as (db, collection, parameter):
        yield
        # Entity purges may cover compound routes. Push the containment predicate
        # into SQL so only reservations matching every selected dimension are deleted.
        with _cursor(db) as cursor:
            if parameter == "%s":
                _delete_reservations_pg(cursor, collection, routing)
            else:
                _delete_reservations_sqlite(cursor, collection, routing)
        db.commit()
