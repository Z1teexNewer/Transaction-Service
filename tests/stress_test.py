import argparse
import asyncio
import os
import sys
import uuid
from collections import Counter
from pathlib import Path

import httpx
import psycopg

BASE_URL = os.getenv("TEST_BASE_URL", "http://localhost:8080")
USER_A_ID = os.getenv("TEST_USER_A_ID", "04b28368-1e76-4b3a-8db1-836187be4417")
USER_B_ID = os.getenv("TEST_USER_B_ID", "8067012b-79a8-43a2-89cb-27848c8a7345")
ACCOUNT_A_ID = os.getenv("TEST_ACCOUNT_A_ID", "e28b8891-3634-451b-821b-70641bdcbbec")
ACCOUNT_B_ID = os.getenv("TEST_ACCOUNT_B_ID", "a8cf7cd3-87fa-48c2-b305-d48ac0dabdcd")

CONCURRENCY = 25
ENV_PATH = Path(__file__).resolve().parent.parent / ".env"


def load_dotenv(path: Path) -> None:
    if not path.exists():
        return
    for raw_line in path.read_text(encoding="utf-8").splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        key = key.strip()
        value = value.strip().strip('"').strip("'")
        if key and key not in os.environ:
            os.environ[key] = value


def get_database_url() -> str:
    load_dotenv(ENV_PATH)
    dsn = os.getenv("DATABASE_URL", "").strip()
    if not dsn:
        raise RuntimeError(f"DATABASE_URL is not set in environment or {ENV_PATH}")
    return dsn


def validate_config() -> None:
    for name, val in [
        ("USER_A_ID", USER_A_ID),
        ("USER_B_ID", USER_B_ID),
        ("ACCOUNT_A_ID", ACCOUNT_A_ID),
        ("ACCOUNT_B_ID", ACCOUNT_B_ID),
    ]:
        try:
            uuid.UUID(val)
        except ValueError as exc:
            raise RuntimeError(f"Set a valid UUID for {name} (got {val!r})") from exc


def get_account_info(conn: psycopg.Connection, account_id: str) -> tuple[int, str]:
    with conn.cursor() as cur:
        cur.execute("SELECT balance, currency FROM accounts WHERE id = %s", (account_id,))
        row = cur.fetchone()
        if row is None:
            raise RuntimeError(f"Account {account_id} not found in database")
        return int(row[0]), str(row[1])


def get_balance(conn: psycopg.Connection, account_id: str) -> int:
    balance, _ = get_account_info(conn, account_id)
    return balance


def deposit_from_issuance(conn: psycopg.Connection, account_id: str, amount: int) -> str:
    """Funds a USER account from the SYSTEM ISSUANCE account in double-entry mode."""
    if amount <= 0:
        raise ValueError("Deposit amount must be positive")

    with conn.transaction():
        with conn.cursor() as cur:
            cur.execute("SELECT currency, type FROM accounts WHERE id = %s FOR UPDATE", (account_id,))
            row = cur.fetchone()
            if row is None:
                raise RuntimeError(f"Target account {account_id} not found")
            currency, acc_type = row[0], row[1]
            if acc_type != "USER":
                raise RuntimeError(f"Target account {account_id} must be of type USER")

            cur.execute(
                """
                INSERT INTO accounts (owner_id, currency, balance, type, system_code, status)
                VALUES (NULL, %s, 0, 'SYSTEM', 'ISSUANCE', 'ACTIVE')
                ON CONFLICT (system_code, currency) WHERE system_code IS NOT NULL DO NOTHING
                """,
                (currency,),
            )
            cur.execute(
                """
                SELECT id FROM accounts
                WHERE type = 'SYSTEM' AND system_code = 'ISSUANCE' AND currency = %s
                FOR UPDATE
                """,
                (currency,),
            )
            issuance_id = cur.fetchone()[0]

            cur.execute("UPDATE accounts SET balance = balance - %s WHERE id = %s", (amount, issuance_id))
            cur.execute("UPDATE accounts SET balance = balance + %s WHERE id = %s", (amount, account_id))

            cur.execute(
                """
                INSERT INTO transactions (type, status, description)
                VALUES ('DEPOSIT', 'COMPLETED', 'Stress test top-up from ISSUANCE')
                RETURNING id
                """
            )
            tx_id = str(cur.fetchone()[0])

            cur.execute(
                """
                INSERT INTO entries (transaction_id, account_id, amount)
                VALUES (%s, %s, %s), (%s, %s, %s)
                """,
                (tx_id, issuance_id, -amount, tx_id, account_id, amount),
            )
            return tx_id


def assert_ledger_invariants(conn: psycopg.Connection, label: str) -> None:
    with conn.cursor() as cur:
        cur.execute("SELECT COUNT(*) FROM accounts WHERE type = 'USER' AND balance < 0")
        negative_accounts = cur.fetchone()[0]
        assert negative_accounts == 0, f"[{label}] Found {negative_accounts} USER accounts with negative balance"

        cur.execute(
            """
            SELECT transaction_id, SUM(amount)
            FROM entries
            GROUP BY transaction_id
            HAVING SUM(amount) <> 0
            """
        )
        unbalanced = cur.fetchall()
        assert not unbalanced, f"[{label}] Unbalanced transactions found: {unbalanced}"

        cur.execute("SELECT COALESCE(SUM(amount), 0) FROM entries")
        total_entries_sum = cur.fetchone()[0]
        assert total_entries_sum == 0, f"[{label}] Global SUM(entries.amount) = {total_entries_sum}, expected 0"

        cur.execute(
            """
            SELECT a.id, a.balance, COALESCE(SUM(e.amount), 0) AS entries_sum
            FROM accounts a
            LEFT JOIN entries e ON e.account_id = a.id
            GROUP BY a.id, a.balance
            HAVING a.balance <> COALESCE(SUM(e.amount), 0)
            """
        )
        mismatched = cur.fetchall()
        assert not mismatched, f"[{label}] Balance/entries mismatch (id, balance, entries_sum): {mismatched}"


async def warm_up_pool(client: httpx.AsyncClient, count: int) -> None:
    """Opens keep-alive TCP connections in advance so concurrent bursts hit the server together."""
    responses = await asyncio.gather(*(client.get("/health") for _ in range(count)))
    for r in responses:
        assert r.status_code == 200, f"Warm-up /health failed: {r.status_code}"


async def send_transfer_at_barrier(
    barrier: asyncio.Barrier,
    client: httpx.AsyncClient,
    user_id: str,
    from_account_id: str,
    to_account_id: str,
    amount: int,
    idempotency_key: str,
    description: str = "stress test",
) -> httpx.Response:
    await barrier.wait()
    return await send_transfer(
        client,
        user_id,
        from_account_id,
        to_account_id,
        amount,
        idempotency_key,
        description,
    )


async def send_transfer(
    client: httpx.AsyncClient,
    user_id: str,
    from_account_id: str,
    to_account_id: str,
    amount: int,
    idempotency_key: str,
    description: str = "stress test",
) -> httpx.Response:
    return await client.post(
        "/api/v1/transfers",
        headers={
            "X-User-ID": user_id,
            "Idempotency-Key": idempotency_key,
            "Content-Type": "application/json",
        },
        json={
            "from_account_id": from_account_id,
            "to_account_id": to_account_id,
            "amount": amount,
            "description": description,
        },
    )


async def test_edge_cases(client: httpx.AsyncClient, conn: psycopg.Connection) -> None:
    print("\n=== 1. Edge Cases ===")
    bal_a_start = get_balance(conn, ACCOUNT_A_ID)
    bal_b_start = get_balance(conn, ACCOUNT_B_ID)

    # Self-transfer
    r = await send_transfer(client, USER_A_ID, ACCOUNT_A_ID, ACCOUNT_A_ID, 100, f"edge-self-{uuid.uuid4()}")
    assert r.status_code == 400, f"Self-transfer expected 400, got {r.status_code}: {r.text}"

    # Zero amount
    r = await send_transfer(client, USER_A_ID, ACCOUNT_A_ID, ACCOUNT_B_ID, 0, f"edge-zero-{uuid.uuid4()}")
    assert r.status_code == 400, f"Zero amount expected 400, got {r.status_code}: {r.text}"

    # Negative amount
    r = await send_transfer(client, USER_A_ID, ACCOUNT_A_ID, ACCOUNT_B_ID, -500, f"edge-neg-{uuid.uuid4()}")
    assert r.status_code == 400, f"Negative amount expected 400, got {r.status_code}: {r.text}"

    # IDOR: User B tries to debit User A's account
    r = await send_transfer(client, USER_B_ID, ACCOUNT_A_ID, ACCOUNT_B_ID, 100, f"edge-idor-{uuid.uuid4()}")
    assert r.status_code == 403, f"IDOR expected 403, got {r.status_code}: {r.text}"

    assert get_balance(conn, ACCOUNT_A_ID) == bal_a_start
    assert get_balance(conn, ACCOUNT_B_ID) == bal_b_start

    # Uppercase UUID normalization
    upper_amount = 10
    r = await send_transfer(
        client,
        USER_A_ID.upper(),
        ACCOUNT_A_ID.upper(),
        ACCOUNT_B_ID.upper(),
        upper_amount,
        f"edge-upper-{uuid.uuid4()}",
        description="uppercase uuid check",
    )
    assert r.status_code == 201, f"Uppercase UUID expected 201, got {r.status_code}: {r.text}"
    assert get_balance(conn, ACCOUNT_A_ID) == bal_a_start - upper_amount
    assert get_balance(conn, ACCOUNT_B_ID) == bal_b_start + upper_amount

    assert_ledger_invariants(conn, "Edge Cases")
    print("PASS: self-transfer (400), zero/negative (400), IDOR (403), uppercase UUID (201)")


async def test_idempotency_flood(client: httpx.AsyncClient, conn: psycopg.Connection) -> None:
    print(f"\n=== 2. Idempotency Flood ({CONCURRENCY} parallel requests, same key) ===")
    bal_a_before = get_balance(conn, ACCOUNT_A_ID)
    bal_b_before = get_balance(conn, ACCOUNT_B_ID)
    amount = 100
    assert bal_a_before >= amount, f"Account A balance ({bal_a_before}) is too low for Idempotency Flood"

    shared_key = f"idem-flood-{uuid.uuid4()}"
    await warm_up_pool(client, CONCURRENCY)
    barrier = asyncio.Barrier(CONCURRENCY)
    tasks = [
        send_transfer_at_barrier(barrier, client, USER_A_ID, ACCOUNT_A_ID, ACCOUNT_B_ID, amount, shared_key, "idem flood")
        for _ in range(CONCURRENCY)
    ]
    responses = await asyncio.gather(*tasks)
    statuses = Counter(r.status_code for r in responses)
    print(f"Status distribution: {dict(statuses)}")

    assert set(statuses.keys()).issubset({201, 409}), f"Unexpected statuses during idempotency flood: {statuses}"
    assert statuses[201] >= 1, f"Expected at least one 201, got {statuses}"
    if statuses[409] == 0:
        print("NOTE: all requests returned 201 (winner finished before peers reached DB; increase CONCURRENCY to stress IN_PROGRESS harder)")

    tx_ids = {r.json()["transaction_id"] for r in responses if r.status_code == 201}
    assert len(tx_ids) == 1, f"Expected exactly 1 unique transaction_id, got {tx_ids}"

    assert get_balance(conn, ACCOUNT_A_ID) == bal_a_before - amount, "Account A debited more than once!"
    assert get_balance(conn, ACCOUNT_B_ID) == bal_b_before + amount, "Account B credited more than once!"

    # Replay after completion must return the same cached transaction without changing balances.
    replay = await send_transfer(client, USER_A_ID, ACCOUNT_A_ID, ACCOUNT_B_ID, amount, shared_key, "idem flood")
    assert replay.status_code == 201, f"Cached replay expected 201, got {replay.status_code}: {replay.text}"
    assert replay.json()["transaction_id"] == next(iter(tx_ids)), "Replay returned a different transaction_id"
    assert get_balance(conn, ACCOUNT_A_ID) == bal_a_before - amount

    # Tampering: same key with a different amount must be rejected with 409 Conflict.
    tamper = await send_transfer(client, USER_A_ID, ACCOUNT_A_ID, ACCOUNT_B_ID, amount + 1, shared_key, "idem flood")
    assert tamper.status_code == 409, f"Key reuse tampering expected 409, got {tamper.status_code}: {tamper.text}"
    assert get_balance(conn, ACCOUNT_A_ID) == bal_a_before - amount

    assert_ledger_invariants(conn, "Idempotency Flood")
    print("PASS: single debit confirmed, cached replay matched, payload tampering rejected (409)")


async def test_deadlock_stress(client: httpx.AsyncClient, conn: psycopg.Connection) -> None:
    print(f"\n=== 3. Deadlock Stress ({CONCURRENCY} A->B + {CONCURRENCY} B->A parallel) ===")
    bal_a_before = get_balance(conn, ACCOUNT_A_ID)
    bal_b_before = get_balance(conn, ACCOUNT_B_ID)
    total_before = bal_a_before + bal_b_before
    step_amount = 10

    assert bal_a_before >= CONCURRENCY * step_amount, (
        f"Account A balance ({bal_a_before}) should be >= {CONCURRENCY * step_amount} for Deadlock Stress"
    )
    assert bal_b_before >= CONCURRENCY * step_amount, (
        f"Account B balance ({bal_b_before}) should be >= {CONCURRENCY * step_amount} for Deadlock Stress"
    )

    await warm_up_pool(client, CONCURRENCY * 2)
    barrier = asyncio.Barrier(CONCURRENCY * 2)
    tasks_ab = [
        send_transfer_at_barrier(
            barrier, client, USER_A_ID, ACCOUNT_A_ID, ACCOUNT_B_ID, step_amount, f"dl-ab-{i}-{uuid.uuid4()}", "dl ab"
        )
        for i in range(CONCURRENCY)
    ]
    tasks_ba = [
        send_transfer_at_barrier(
            barrier, client, USER_B_ID, ACCOUNT_B_ID, ACCOUNT_A_ID, step_amount, f"dl-ba-{i}-{uuid.uuid4()}", "dl ba"
        )
        for i in range(CONCURRENCY)
    ]

    results = await asyncio.gather(*(tasks_ab + tasks_ba))
    ab_results = results[:CONCURRENCY]
    ba_results = results[CONCURRENCY:]

    ab_statuses = Counter(r.status_code for r in ab_results)
    ba_statuses = Counter(r.status_code for r in ba_results)
    print(f"A->B statuses: {dict(ab_statuses)} | B->A statuses: {dict(ba_statuses)}")

    all_statuses = ab_statuses + ba_statuses
    assert 500 not in all_statuses, f"Internal server errors detected: {all_statuses}"
    assert 503 not in all_statuses, f"Unresolved deadlocks (503) detected: {all_statuses}"

    bal_a_after = get_balance(conn, ACCOUNT_A_ID)
    bal_b_after = get_balance(conn, ACCOUNT_B_ID)
    assert bal_a_after + bal_b_after == total_before, (
        f"Total balance drifted: before={total_before}, after={bal_a_after + bal_b_after}"
    )

    expected_a = bal_a_before - ab_statuses[201] * step_amount + ba_statuses[201] * step_amount
    expected_b = bal_b_before + ab_statuses[201] * step_amount - ba_statuses[201] * step_amount
    assert bal_a_after == expected_a, f"Account A mismatch: expected {expected_a}, got {bal_a_after}"
    assert bal_b_after == expected_b, f"Account B mismatch: expected {expected_b}, got {bal_b_after}"

    assert_ledger_invariants(conn, "Deadlock Stress")
    print(f"PASS: 0 deadlocks, total A+B conserved ({total_before})")


async def test_double_spend(client: httpx.AsyncClient, conn: psycopg.Connection) -> None:
    print(f"\n=== 4. Race Condition / Double Spend ({CONCURRENCY} parallel full-balance drains) ===")
    full_balance = get_balance(conn, ACCOUNT_A_ID)
    bal_b_before = get_balance(conn, ACCOUNT_B_ID)
    assert full_balance > 0, f"Account A balance must be > 0 before Double Spend test (got {full_balance})"

    await warm_up_pool(client, CONCURRENCY)
    barrier = asyncio.Barrier(CONCURRENCY)
    tasks = [
        send_transfer_at_barrier(
            barrier,
            client,
            USER_A_ID,
            ACCOUNT_A_ID,
            ACCOUNT_B_ID,
            full_balance,
            f"double-spend-{i}-{uuid.uuid4()}",
            "double spend attempt",
        )
        for i in range(CONCURRENCY)
    ]
    responses = await asyncio.gather(*tasks)
    statuses = Counter(r.status_code for r in responses)
    print(f"Status distribution: {dict(statuses)}")

    assert statuses[201] == 1, f"Expected exactly 1 successful transfer, got {statuses}"
    assert statuses[409] == CONCURRENCY - 1, f"Expected {CONCURRENCY - 1} conflicts (409), got {statuses}"

    bal_a_after = get_balance(conn, ACCOUNT_A_ID)
    bal_b_after = get_balance(conn, ACCOUNT_B_ID)
    assert bal_a_after == 0, f"Expected Account A balance = 0, got {bal_a_after}"
    assert bal_b_after == bal_b_before + full_balance, (
        f"Expected Account B balance = {bal_b_before + full_balance}, got {bal_b_after}"
    )

    assert_ledger_invariants(conn, "Double Spend")
    print(f"PASS: exactly 1 of {CONCURRENCY} succeeded, Account A = 0, Account B = {bal_b_after}")


async def main() -> None:
    parser = argparse.ArgumentParser(description="Concurrency and invariant stress test for Transaction Service")
    parser.add_argument(
        "--topup",
        type=int,
        default=0,
        help="Optional amount (in minor units) to deposit from SYSTEM ISSUANCE into both accounts before running tests",
    )
    args = parser.parse_args()

    validate_config()
    dsn = get_database_url()

    with psycopg.connect(dsn, autocommit=True) as conn:
        if args.topup > 0:
            tx_a = deposit_from_issuance(conn, ACCOUNT_A_ID, args.topup)
            tx_b = deposit_from_issuance(conn, ACCOUNT_B_ID, args.topup)
            print(f"Topped up Account A (+{args.topup}, tx={tx_a}) and Account B (+{args.topup}, tx={tx_b})")

        bal_a, cur_a = get_account_info(conn, ACCOUNT_A_ID)
        bal_b, cur_b = get_account_info(conn, ACCOUNT_B_ID)
        assert cur_a == cur_b, f"Accounts must have the same currency (A={cur_a}, B={cur_b})"
        print(f"Initial state: A={bal_a} {cur_a}, B={bal_b} {cur_b}")
        assert_ledger_invariants(conn, "Pre-check")

        limits = httpx.Limits(max_connections=CONCURRENCY * 2 + 10, max_keepalive_connections=CONCURRENCY * 2)
        async with httpx.AsyncClient(base_url=BASE_URL, timeout=15.0, limits=limits) as client:
            health = await client.get("/health")
            assert health.status_code == 200, f"Service /health failed: {health.status_code} {health.text}"

            await test_edge_cases(client, conn)
            await test_idempotency_flood(client, conn)
            await test_deadlock_stress(client, conn)
            await test_double_spend(client, conn)

    print("\nALL STRESS TESTS PASSED!")


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except AssertionError as exc:
        print(f"\nTEST FAILED: {exc}", file=sys.stderr)
        sys.exit(1)
    except Exception as exc:
        print(f"\nERROR: {exc}", file=sys.stderr)
        sys.exit(1)
