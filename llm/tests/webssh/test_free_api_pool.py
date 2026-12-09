"""
Tests for FreeAPIPool rate limiting, cooldown, and FailoverClient.
"""
import time
from unittest.mock import MagicMock, patch, PropertyMock

import pytest

from webssh.free_api_pool import (
    FreeAPIPool,
    FailoverClient,
    FreeAPIExhaustedError,
    APIEndpoint,
)


# ------------------------------------------------------------------
# Helpers
# ------------------------------------------------------------------

def _make_pool_with_redis(mock_redis, endpoints=None):
    """Create a pool with mocked Redis and optional endpoints."""
    pool = FreeAPIPool.__new__(FreeAPIPool)
    pool._redis_url = "redis://fake"
    pool._rate_limit = 3
    pool._endpoints = []
    pool._cooldowns = {}
    pool._redis = mock_redis

    if endpoints:
        for ep in endpoints:
            pool._endpoints.append(ep)

    return pool


def _make_endpoint(api_base="https://api1.test", model="m1", cooldown=60):
    ep = APIEndpoint.__new__(APIEndpoint)
    ep.api_base = api_base
    ep.api_key = "sk-test"
    ep.model = model
    ep.cooldown_seconds = cooldown
    ep._client = MagicMock()
    ep._client.base_url = api_base
    return ep


# ----------------------------------------------------------------==
# Daily rate limiting
# ----------------------------------------------------------------==

class TestDailyRateLimit:

    def test_first_request_allowed(self):
        redis = MagicMock()
        redis.get.return_value = None
        pool = _make_pool_with_redis(redis)
        assert pool.check_rate_limit("user1") is True

    def test_under_limit_allowed(self):
        redis = MagicMock()
        redis.get.return_value = "2"
        pool = _make_pool_with_redis(redis)
        assert pool.check_rate_limit("user1") is True

    def test_at_limit_blocked(self):
        redis = MagicMock()
        redis.get.return_value = "3"
        pool = _make_pool_with_redis(redis)
        assert pool.check_rate_limit("user1") is False

    def test_over_limit_blocked(self):
        redis = MagicMock()
        redis.get.return_value = "10"
        pool = _make_pool_with_redis(redis)
        assert pool.check_rate_limit("user1") is False

    def test_record_request_increments(self):
        redis = MagicMock()
        pipe = MagicMock()
        redis.pipeline.return_value = pipe
        pipe.execute.return_value = [None, None]

        pool = _make_pool_with_redis(redis)
        pool.record_request("user1")

        redis.pipeline.assert_called_once()
        pipe.incr.assert_called_once()
        pipe.expire.assert_called_once()

    def test_different_users_independent(self):
        redis = MagicMock()
        redis.get.side_effect = lambda key: "3" if "user1" in key else None

        pool = _make_pool_with_redis(redis)
        assert pool.check_rate_limit("user1") is False
        assert pool.check_rate_limit("user2") is True

    def test_redis_down_allows(self):
        redis = MagicMock()
        redis.get.side_effect = Exception("connection refused")

        pool = _make_pool_with_redis(redis)
        pool._redis = None  # simulate Redis unavailable

        # _get_redis returns None, so rate limit check returns True
        with patch.object(pool, '_get_redis', return_value=None):
            assert pool.check_rate_limit("user1") is True

    def test_get_remaining_full(self):
        redis = MagicMock()
        redis.get.return_value = None
        pool = _make_pool_with_redis(redis)
        assert pool.get_remaining("user1") == 3

    def test_get_remaining_partial(self):
        redis = MagicMock()
        redis.get.return_value = "1"
        pool = _make_pool_with_redis(redis)
        assert pool.get_remaining("user1") == 2

    def test_get_remaining_exhausted(self):
        redis = MagicMock()
        redis.get.return_value = "5"
        pool = _make_pool_with_redis(redis)
        assert pool.get_remaining("user1") == 0

    def test_daily_key_format(self):
        pool = _make_pool_with_redis(MagicMock())
        key = pool._daily_key("user1")
        today = time.strftime("%Y-%m-%d", time.localtime())
        assert key == f"free_api:daily:user1:{today}"


# ----------------------------------------------------------------==
# Cooldown
# ------------------------------------------------------------------

class TestCooldown:

    def test_endpoint_available_initially(self):
        pool = _make_pool_with_redis(MagicMock(), [_make_endpoint()])
        assert pool._is_cooled_down(0) is True

    def test_set_cooldown_blocks(self):
        pool = _make_pool_with_redis(MagicMock(), [_make_endpoint(cooldown=300)])
        pool.set_cooldown(0)
        assert pool._is_cooled_down(0) is False

    def test_cooldown_expires(self):
        pool = _make_pool_with_redis(MagicMock(), [_make_endpoint(cooldown=1)])
        pool._cooldowns[0] = type('', (), {'until': time.time() - 1})()
        assert pool._is_cooled_down(0) is True

    def test_acquire_skips_cooled_down(self):
        ep1 = _make_endpoint(api_base="https://api1.test", model="m1")
        ep2 = _make_endpoint(api_base="https://api2.test", model="m2")
        pool = _make_pool_with_redis(MagicMock(), [ep1, ep2])

        pool.set_cooldown(0)
        result = pool.acquire()
        assert result is not None
        client, model, idx = result
        assert idx == 1
        assert model == "m2"

    def test_acquire_returns_none_when_all_cooled(self):
        ep1 = _make_endpoint(api_base="https://api1.test")
        ep2 = _make_endpoint(api_base="https://api2.test")
        pool = _make_pool_with_redis(MagicMock(), [ep1, ep2])

        pool.set_cooldown(0)
        pool.set_cooldown(1)
        assert pool.acquire() is None

    def test_acquire_returns_first_available(self):
        ep1 = _make_endpoint(api_base="https://api1.test", model="m1")
        ep2 = _make_endpoint(api_base="https://api2.test", model="m2")
        pool = _make_pool_with_redis(MagicMock(), [ep1, ep2])

        result = pool.acquire()
        assert result is not None
        _, model, idx = result
        assert idx == 0
        assert model == "m1"

    def test_acquire_empty_pool(self):
        pool = _make_pool_with_redis(MagicMock(), [])
        assert pool.acquire() is None


# ----------------------------------------------------------------==
# acquire_for_user (rate limit + cooldown combined)
# ------------------------------------------------------------------

class TestAcquireForUser:

    def test_rate_limited_returns_none(self):
        redis = MagicMock()
        redis.get.return_value = "3"
        pool = _make_pool_with_redis(redis, [_make_endpoint()])
        assert pool.acquire_for_user("user1") is None

    def test_empty_pool_returns_none(self):
        redis = MagicMock()
        redis.get.return_value = None
        pool = _make_pool_with_redis(redis, [])
        assert pool.acquire_for_user("user1") is None

    def test_success_returns_tuple(self):
        redis = MagicMock()
        redis.get.return_value = None
        pool = _make_pool_with_redis(redis, [_make_endpoint()])
        result = pool.acquire_for_user("user1")
        assert result is not None
        client, model, idx = result
        assert idx == 0


# ----------------------------------------------------------------==
# FailoverClient
# ------------------------------------------------------------------

class TestFailoverClient:

    def test_mimics_openai_interface(self):
        pool = _make_pool_with_redis(MagicMock(), [_make_endpoint()])
        fc = FailoverClient(pool, "user1")
        # client.chat.completions.create should all return self
        assert fc.chat is fc
        assert fc.completions is fc

    def test_acquire_success(self):
        redis = MagicMock()
        redis.get.return_value = None
        pool = _make_pool_with_redis(redis, [_make_endpoint()])

        fc = FailoverClient(pool, "user1")
        fc.acquire()
        assert fc._client is not None
        assert fc._model == "m1"
        assert fc._idx == 0

    def test_acquire_exhausted_raises(self):
        redis = MagicMock()
        redis.get.return_value = None
        pool = _make_pool_with_redis(redis, [])

        fc = FailoverClient(pool, "user1")
        with pytest.raises(FreeAPIExhaustedError):
            fc.acquire()

    def test_create_delegates_to_client(self):
        ep = _make_endpoint()
        mock_stream = MagicMock()
        ep._client.chat.completions.create.return_value = mock_stream

        pool = _make_pool_with_redis(MagicMock(), [ep])
        fc = FailoverClient(pool, "user1")
        fc._client = ep._client
        fc._model = "m1"
        fc._idx = 0

        result = fc.create(messages=[{"role": "user", "content": "hi"}], stream=True)
        assert result is mock_stream
        ep._client.chat.completions.create.assert_called_once()

    def test_create_overrides_model(self):
        ep = _make_endpoint(model="custom-model")
        ep._client.chat.completions.create.return_value = MagicMock()

        pool = _make_pool_with_redis(MagicMock(), [ep])
        fc = FailoverClient(pool, "user1")
        fc._client = ep._client
        fc._model = "custom-model"
        fc._idx = 0

        fc.create(messages=[])
        call_kwargs = ep._client.chat.completions.create.call_args
        assert call_kwargs[1]["model"] == "custom-model"

    def test_failover_on_429(self):
        ep1 = _make_endpoint(api_base="https://api1.test", model="m1")
        ep2 = _make_endpoint(api_base="https://api2.test", model="m2")

        # First endpoint raises 429
        exc429 = Exception("Rate limit 429")
        exc429.status_code = 429
        ep1._client.chat.completions.create.side_effect = exc429
        ep2._client.chat.completions.create.return_value = MagicMock(name="stream2")

        pool = _make_pool_with_redis(MagicMock(), [ep1, ep2])
        fc = FailoverClient(pool, "user1")
        fc._client = ep1._client
        fc._model = "m1"
        fc._idx = 0

        result = fc.create(messages=[])
        assert result is not None
        assert fc._idx == 1
        assert fc._model == "m2"
        # ep1 should be in cooldown now
        assert pool._is_cooled_down(0) is False
        # ep2 was called
        ep2._client.chat.completions.create.assert_called_once()

    def test_failover_on_quota_error(self):
        ep1 = _make_endpoint(api_base="https://api1.test")
        ep2 = _make_endpoint(api_base="https://api2.test", model="m2")

        ep1._client.chat.completions.create.side_effect = Exception("Insufficient quota")
        ep2._client.chat.completions.create.return_value = MagicMock()

        pool = _make_pool_with_redis(MagicMock(), [ep1, ep2])
        fc = FailoverClient(pool, "user1")
        fc._client = ep1._client
        fc._model = "m1"
        fc._idx = 0

        result = fc.create(messages=[])
        assert fc._idx == 1

    def test_failover_all_exhausted_raises(self):
        ep1 = _make_endpoint(api_base="https://api1.test")
        ep2 = _make_endpoint(api_base="https://api2.test")

        exc429 = Exception("429 Too Many Requests")
        ep1._client.chat.completions.create.side_effect = exc429
        ep2._client.chat.completions.create.side_effect = exc429

        pool = _make_pool_with_redis(MagicMock(), [ep1, ep2])
        fc = FailoverClient(pool, "user1")
        fc._client = ep1._client
        fc._model = "m1"
        fc._idx = 0

        with pytest.raises(FreeAPIExhaustedError):
            fc.create(messages=[])

    def test_non_retryable_error_propagates(self):
        ep = _make_endpoint()
        ep._client.chat.completions.create.side_effect = ValueError("Bad request")

        pool = _make_pool_with_redis(MagicMock(), [ep])
        fc = FailoverClient(pool, "user1")
        fc._client = ep._client
        fc._model = "m1"
        fc._idx = 0

        with pytest.raises(ValueError, match="Bad request"):
            fc.create(messages=[])

    def test_base_url_property(self):
        ep = _make_endpoint(api_base="https://my-api.test")
        pool = _make_pool_with_redis(MagicMock(), [ep])
        fc = FailoverClient(pool, "user1")
        fc._client = ep._client
        assert fc.base_url == "https://my-api.test"

    def test_base_url_none_client(self):
        pool = _make_pool_with_redis(MagicMock(), [])
        fc = FailoverClient(pool, "user1")
        assert fc.base_url == ""

    def test_is_retryable_429_status_code(self):
        exc = Exception("rate limited")
        exc.status_code = 429
        assert FailoverClient._is_retryable(exc) is True

    def test_is_retryable_429_in_message(self):
        assert FailoverClient._is_retryable(Exception("Error 429")) is True

    def test_is_retryable_rate_in_message(self):
        assert FailoverClient._is_retryable(Exception("Rate limit exceeded")) is True

    def test_is_retryable_quota_in_message(self):
        assert FailoverClient._is_retryable(Exception("Quota exceeded")) is True

    def test_is_not_retryable_other(self):
        assert FailoverClient._is_retryable(Exception("Connection timeout")) is False

    def test_three_endpoint_failover_chain(self):
        ep1 = _make_endpoint(api_base="https://api1.test", model="m1")
        ep2 = _make_endpoint(api_base="https://api2.test", model="m2")
        ep3 = _make_endpoint(api_base="https://api3.test", model="m3")

        exc429 = Exception("429")
        ep1._client.chat.completions.create.side_effect = exc429
        ep2._client.chat.completions.create.side_effect = exc429
        ep3._client.chat.completions.create.return_value = MagicMock(name="stream3")

        pool = _make_pool_with_redis(MagicMock(), [ep1, ep2, ep3])
        fc = FailoverClient(pool, "user1")
        fc._client = ep1._client
        fc._model = "m1"
        fc._idx = 0

        result = fc.create(messages=[])
        assert fc._idx == 2
        assert fc._model == "m3"
        assert pool._is_cooled_down(0) is False
        assert pool._is_cooled_down(1) is False
        assert pool._is_cooled_down(2) is True
