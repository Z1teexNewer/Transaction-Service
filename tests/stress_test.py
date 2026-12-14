import argparse
import asyncio
import os
import sys
import uuid
from collections import Counter
from dataclasses import dataclass
from pathlib import Path

import httpx
import psycopg

BASE_URL = os.getenv("TEST_BASE_URL", "http://localhost:8080")
CONCURRENCY = 25
ENV_PATH = Path(__file__).resolve().parent.parent / ".env"


@dataclass
class TestActor:
    user_id: str
    email: str
    token: str
    account_id: str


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


def get_required_env(name: str) -> str:
    load_dotenv(ENV_PATH)
    val = os.getenv(name, "").strip()
    if not val:
        raise RuntimeError(f"{name} is not set in environment or {ENV_PATH}")
    return val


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


async def register_and_create_account(client: httpx.AsyncClient, prefix: str, currency: str = "RUB") -> TestActor:
    email = f"{prefix}-{uuid.uuid4().hex[:10]}@example.com"
    password = "stress-password-123"
    reg = await client.post(
        "/api/v1/auth/register",
        json={"username": prefix, "email": email, "password": password},
    )
    assert reg.status_code == 201, f"Register {prefix} failed: {reg.status_code} {reg.text}"
    reg_data = reg.json()

    login = await client.post(
        "/api/v1/auth/login",
        json={"email": email.upper(), "password": password},
    )
    assert login.status_code == 200, f"Login {prefix} failed: {login.status_code} {login.text}"
    token = login.json()["access_token"]

    acc = await client.post(
        "/api/v1/accounts",
        headers={"Authorization": f"Bearer {token}"},
        json={"currency": currency},
    )
    assert acc.status_code == 201, f"Create account for {prefix} failed: {acc.status_code} {acc.text}"

    return TestActor(
        user_id=reg_data["user_id"],
        email=email,
        token=token,
        account_id=acc.json()["id"],
    )


async def send_deposit(
    client: httpx.AsyncClient,
    admin_key: str | None,
    token: str,
    account_id: str,
    amount: int,
    idempotency_key: str,
    description: str = "stress deposit",
) -> httpx.Response:
    headers = {
        "Authorization": f"Bearer {token}",
        "Idempotency-Key": idempotency_key,
        "Content-Type": "application/json",
    }
    if admin_key is not None:
        headers["X-Admin-Key"] = admin_key
    return await client.post(
        "/api/v1/deposits",
        headers=headers,
        json={"account_id": account_id, "amount": amount, "description": description},
    )


async def send_transfer_at_barrier(
    barrier: asyncio.Barrier,
    client: httpx.AsyncClient,
    token: str,
    from_account_id: str,
    to_account_id: str,
    amount: int,
    idempotency_key: str,
    description: str = "stress test",
) -> httpx.Response:
    await barrier.wait()
    return await send_transfer(
        client,
        token,
        from_account_id,
        to_account_id,
        amount,
        idempotency_key,
        description,
    )


async def send_transfer(
    client: httpx.AsyncClient,
    token: str,
    from_account_id: str,
    to_account_id: str,
    amount: int,
    idempotency_key: str,
    description: str = "stress test",
) -> httpx.Response:
    return await client.post(
        "/api/v1/transfers",
        headers={
            "Authorization": f"Bearer {token}",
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


async def test_deposits_and_accounts(
    client: httpx.AsyncClient,
    conn: psycopg.Connection,
    admin_key: str,
    actor_a: TestActor,
    actor_b: TestActor,
    topup_amount: int,
) -> None:
    print("\n=== 0. Deposits (X-Admin-Key + JWT), Accounts & Keyset History ===")

    # Missing X-Admin-Key -> 401 UNAUTHORIZED
    r = await send_deposit(client, None, actor_a.token, actor_a.account_id, 100, f"dep-no-admin-{uuid.uuid4()}")
    assert r.status_code == 401 and r.json().get("code") == "UNAUTHORIZED", f"Expected 401 UNAUTHORIZED, got {r.status_code}: {r.text}"

    # IDOR deposit (Actor B tries to deposit into Actor A's account) -> 403 FORBIDDEN
    r = await send_deposit(client, admin_key, actor_b.token, actor_a.account_id, 100, f"dep-idor-{uuid.uuid4()}")
    assert r.status_code == 403 and r.json().get("code") == "FORBIDDEN", f"Expected 403 FORBIDDEN, got {r.status_code}: {r.text}"

    # Deposit with idempotency replay & tampering check
    dep_key = f"dep-a-{uuid.uuid4()}"
    r1 = await send_deposit(client, admin_key, actor_a.token, actor_a.account_id, topup_amount, dep_key, "initial topup A")
    assert r1.status_code == 201, f"Deposit A failed: {r1.status_code} {r1.text}"

    r_replay = await send_deposit(client, admin_key, actor_a.token, actor_a.account_id, topup_amount, dep_key, "initial topup A")
    assert r_replay.status_code == 201 and r_replay.json()["transaction_id"] == r1.json()["transaction_id"], "Deposit replay mismatch"

    r_tamper = await send_deposit(client, admin_key, actor_a.token, actor_a.account_id, topup_amount + 1, dep_key, "initial topup A")
    assert r_tamper.status_code == 409 and r_tamper.json().get("code") == "IDEMPOTENCY_CONFLICT", (
        f"Deposit tampering expected 409 IDEMPOTENCY_CONFLICT, got {r_tamper.status_code}: {r_tamper.text}"
    )

    # Top up B as well
    r_b = await send_deposit(client, admin_key, actor_b.token, actor_b.account_id, topup_amount, f"dep-b-{uuid.uuid4()}", "initial topup B")
    assert r_b.status_code == 201, f"Deposit B failed: {r_b.status_code} {r_b.text}"

    # List accounts returns only current user's accounts
    list_a = await client.get("/api/v1/accounts", headers={"Authorization": f"Bearer {actor_a.token}"})
    assert list_a.status_code == 200
    acc_ids = [a["id"] for a in list_a.json()["accounts"]]
    assert actor_a.account_id in acc_ids and actor_b.account_id not in acc_ids

    # History IDOR check
    hist_idor = await client.get(
        f"/api/v1/accounts/{actor_a.account_id}/transactions",
        headers={"Authorization": f"Bearer {actor_b.token}"},
    )
    assert hist_idor.status_code == 403 and hist_idor.json().get("code") == "FORBIDDEN"

    assert_ledger_invariants(conn, "Deposits & Accounts")
    print("PASS: deposit auth (401/403), idempotency replay/conflict, accounts list, history IDOR")


async def test_edge_cases(client: httpx.AsyncClient, conn: psycopg.Connection, actor_a: TestActor, actor_b: TestActor) -> None:
    print("\n=== 1. Edge Cases ===")
    bal_a_start = get_balance(conn, actor_a.account_id)
    bal_b_start = get_balance(conn, actor_b.account_id)

    # Self-transfer
    r = await send_transfer(client, actor_a.token, actor_a.account_id, actor_a.account_id, 100, f"edge-self-{uuid.uuid4()}")
    assert r.status_code == 400 and r.json().get("code") == "SAME_ACCOUNT", f"Self-transfer expected 400 SAME_ACCOUNT, got {r.status_code}: {r.text}"

    # Zero amount
    r = await send_transfer(client, actor_a.token, actor_a.account_id, actor_b.account_id, 0, f"edge-zero-{uuid.uuid4()}")
    assert r.status_code == 400 and r.json().get("code") == "INVALID_AMOUNT", f"Zero amount expected 400 INVALID_AMOUNT, got {r.status_code}: {r.text}"

    # Negative amount
    r = await send_transfer(client, actor_a.token, actor_a.account_id, actor_b.account_id, -500, f"edge-neg-{uuid.uuid4()}")
    assert r.status_code == 400 and r.json().get("code") == "INVALID_AMOUNT", f"Negative amount expected 400 INVALID_AMOUNT, got {r.status_code}: {r.text}"

    # IDOR: User B tries to debit User A's account
    r = await send_transfer(client, actor_b.token, actor_a.account_id, actor_b.account_id, 100, f"edge-idor-{uuid.uuid4()}")
    assert r.status_code == 403 and r.json().get("code") == "FORBIDDEN", f"IDOR expected 403 FORBIDDEN, got {r.status_code}: {r.text}"

    assert get_balance(conn, actor_a.account_id) == bal_a_start
    assert get_balance(conn, actor_b.account_id) == bal_b_start

    # Uppercase UUID normalization
    upper_amount = 10
    r = await send_transfer(
        client,
        actor_a.token,
        actor_a.account_id.upper(),
        actor_b.account_id.upper(),
        upper_amount,
        f"edge-upper-{uuid.uuid4()}",
        description="uppercase uuid check",
    )
    assert r.status_code == 201, f"Uppercase UUID expected 201, got {r.status_code}: {r.text}"
    assert get_balance(conn, actor_a.account_id) == bal_a_start - upper_amount
    assert get_balance(conn, actor_b.account_id) == bal_b_start + upper_amount

    assert_ledger_invariants(conn, "Edge Cases")
    print("PASS: self-transfer (400), zero/negative (400), IDOR (403), uppercase UUID (201)")


async def test_idempotency_flood(client: httpx.AsyncClient, conn: psycopg.Connection, actor_a: TestActor, actor_b: TestActor) -> None:
    print(f"\n=== 2. Idempotency Flood ({CONCURRENCY} parallel requests, same key) ===")
    bal_a_before = get_balance(conn, actor_a.account_id)
    bal_b_before = get_balance(conn, actor_b.account_id)
    amount = 100
    assert bal_a_before >= amount, f"Account A balance ({bal_a_before}) is too low for Idempotency Flood"

    shared_key = f"idem-flood-{uuid.uuid4()}"
    await warm_up_pool(client, CONCURRENCY)
    barrier = asyncio.Barrier(CONCURRENCY)
    tasks = [
        send_transfer_at_barrier(barrier, client, actor_a.token, actor_a.account_id, actor_b.account_id, amount, shared_key, "idem flood")
        for _ in range(CONCURRENCY)
    ]
    responses = await asyncio.gather(*tasks)
    statuses = Counter(r.status_code for r in responses)
    print(f"Status distribution: {dict(statuses)}")

    assert set(statuses.keys()).issubset({201, 409}), f"Unexpected statuses during idempotency flood: {statuses}"
    assert statuses[201] >= 1, f"Expected at least one 201, got {statuses}"

    tx_ids = {r.json()["transaction_id"] for r in responses if r.status_code == 201}
    assert len(tx_ids) == 1, f"Expected exactly 1 unique transaction_id, got {tx_ids}"

    assert get_balance(conn, actor_a.account_id) == bal_a_before - amount, "Account A debited more than once!"
    assert get_balance(conn, actor_b.account_id) == bal_b_before + amount, "Account B credited more than once!"

    replay = await send_transfer(client, actor_a.token, actor_a.account_id, actor_b.account_id, amount, shared_key, "idem flood")
    assert replay.status_code == 201, f"Cached replay expected 201, got {replay.status_code}: {replay.text}"
    assert replay.json()["transaction_id"] == next(iter(tx_ids)), "Replay returned a different transaction_id"

    tamper = await send_transfer(client, actor_a.token, actor_a.account_id, actor_b.account_id, amount + 1, shared_key, "idem flood")
    assert tamper.status_code == 409 and tamper.json().get("code") == "IDEMPOTENCY_CONFLICT", (
        f"Key reuse tampering expected 409 IDEMPOTENCY_CONFLICT, got {tamper.status_code}: {tamper.text}"
    )

    assert_ledger_invariants(conn, "Idempotency Flood")
    print("PASS: single debit confirmed, cached replay matched, payload tampering rejected (409)")


async def test_deadlock_stress(client: httpx.AsyncClient, conn: psycopg.Connection, actor_a: TestActor, actor_b: TestActor) -> None:
    print(f"\n=== 3. Deadlock Stress ({CONCURRENCY} A->B + {CONCURRENCY} B->A parallel) ===")
    bal_a_before = get_balance(conn, actor_a.account_id)
    bal_b_before = get_balance(conn, actor_b.account_id)
    total_before = bal_a_before + bal_b_before
    step_amount = 10

    assert bal_a_before >= CONCURRENCY * step_amount
    assert bal_b_before >= CONCURRENCY * step_amount

    await warm_up_pool(client, CONCURRENCY * 2)
    barrier = asyncio.Barrier(CONCURRENCY * 2)
    tasks_ab = [
        send_transfer_at_barrier(
            barrier, client, actor_a.token, actor_a.account_id, actor_b.account_id, step_amount, f"dl-ab-{i}-{uuid.uuid4()}", "dl ab"
        )
        for i in range(CONCURRENCY)
    ]
    tasks_ba = [
        send_transfer_at_barrier(
            barrier, client, actor_b.token, actor_b.account_id, actor_a.account_id, step_amount, f"dl-ba-{i}-{uuid.uuid4()}", "dl ba"
        )
        for i in range(CONCURRENCY)
    ]

    results = await asyncio.gather(*(tasks_ab + tasks_ba))
    ab_statuses = Counter(r.status_code for r in results[:CONCURRENCY])
    ba_statuses = Counter(r.status_code for r in results[CONCURRENCY:])
    print(f"A->B statuses: {dict(ab_statuses)} | B->A statuses: {dict(ba_statuses)}")

    all_statuses = ab_statuses + ba_statuses
    assert 500 not in all_statuses, f"Internal server errors detected: {all_statuses}"
    assert 503 not in all_statuses, f"Unresolved deadlocks (503) detected: {all_statuses}"

    bal_a_after = get_balance(conn, actor_a.account_id)
    bal_b_after = get_balance(conn, actor_b.account_id)
    assert bal_a_after + bal_b_after == total_before

    expected_a = bal_a_before - ab_statuses[201] * step_amount + ba_statuses[201] * step_amount
    expected_b = bal_b_before + ab_statuses[201] * step_amount - ba_statuses[201] * step_amount
    assert bal_a_after == expected_a
    assert bal_b_after == expected_b

    assert_ledger_invariants(conn, "Deadlock Stress")
    print(f"PASS: 0 deadlocks, total A+B conserved ({total_before})")


async def test_double_spend(client: httpx.AsyncClient, conn: psycopg.Connection, actor_a: TestActor, actor_b: TestActor) -> None:
    print(f"\n=== 4. Race Condition / Double Spend ({CONCURRENCY} parallel full-balance drains) ===")
    full_balance = get_balance(conn, actor_a.account_id)
    bal_b_before = get_balance(conn, actor_b.account_id)
    assert full_balance > 0

    await warm_up_pool(client, CONCURRENCY)
    barrier = asyncio.Barrier(CONCURRENCY)
    tasks = [
        send_transfer_at_barrier(
            barrier,
            client,
            actor_a.token,
            actor_a.account_id,
            actor_b.account_id,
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

    bal_a_after = get_balance(conn, actor_a.account_id)
    bal_b_after = get_balance(conn, actor_b.account_id)
    assert bal_a_after == 0
    assert bal_b_after == bal_b_before + full_balance

    # Verify keyset pagination walks all entries of Account A without duplicates
    seen_entries: set[str] = set()
    cursor: str | None = None
    pages = 0
    while True:
        params = {"limit": 10}
        if cursor:
            params["cursor"] = cursor
        resp = await client.get(
            f"/api/v1/accounts/{actor_a.account_id}/transactions",
            headers={"Authorization": f"Bearer {actor_a.token}"},
            params=params,
        )
        assert resp.status_code == 200, f"History page failed: {resp.status_code} {resp.text}"
        data = resp.json()
        for item in data["items"]:
            assert item["entry_id"] not in seen_entries, f"Duplicate entry_id across cursor pages: {item['entry_id']}"
            seen_entries.add(item["entry_id"])
        pages += 1
        if not data["has_more"]:
            break
        cursor = data["next_cursor"]
        assert cursor is not None

    assert_ledger_invariants(conn, "Double Spend")
    print(f"PASS: exactly 1 of {CONCURRENCY} succeeded, keyset pagination walked {len(seen_entries)} entries in {pages} pages")


async def main() -> None:
    parser = argparse.ArgumentParser(description="Concurrency and invariant stress test for Transaction Service")
    parser.add_argument(
        "--topup",
        type=int,
        default=10000,
        help="Initial amount (in minor units) deposited via POST /api/v1/deposits into each test account",
    )
    args = parser.parse_args()
    assert args.topup >= 1000, "--topup must be at least 1000 minor units"

    dsn = get_required_env("DATABASE_URL")
    admin_key = get_required_env("ADMIN_API_KEY")

    with psycopg.connect(dsn, autocommit=True) as conn:
        limits = httpx.Limits(max_connections=CONCURRENCY * 2 + 10, max_keepalive_connections=CONCURRENCY * 2)
        async with httpx.AsyncClient(base_url=BASE_URL, timeout=15.0, limits=limits) as client:
            health = await client.get("/health")
            assert health.status_code == 200, f"Service /health failed: {health.status_code} {health.text}"

            actor_a = await register_and_create_account(client, "stress-a", "RUB")
            actor_b = await register_and_create_account(client, "stress-b", "RUB")
            print(f"Created actors: A={actor_a.account_id}, B={actor_b.account_id}")

            await test_deposits_and_accounts(client, conn, admin_key, actor_a, actor_b, args.topup)
            await test_edge_cases(client, conn, actor_a, actor_b)
            await test_idempotency_flood(client, conn, actor_a, actor_b)
            await test_deadlock_stress(client, conn, actor_a, actor_b)
            await test_double_spend(client, conn, actor_a, actor_b)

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
