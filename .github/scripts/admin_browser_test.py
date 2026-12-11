#!/usr/bin/env python3
"""Exercise the shipped management UI in Chromium, using only fake credentials.

  python3 -m pip install playwright==1.62.0
  python3 -m playwright install --with-deps --only-shell chromium
  python3 .github/scripts/admin_browser_test.py --binary /tmp/decision-adaptor

Screenshots, browser diagnostics, and a Playwright trace are written even when
an assertion fails. This script does not replace the Go scheduling/race tests.
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import re
import traceback
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from admin_fixture import (ADAPTER_KEY, AUDIT_RULE, AUDIT_TEXT, AUTH_FAILURE_INPUT, BAD_INPUT,
                           EMPTY_MARKER_INPUT, Fixture, INVALID_MARKER_INPUT, MODEL, PREFIX,
                           RATE_LIMIT_INPUT, REFUSAL_INPUT, REFUSAL_TEXT, SUB2_BAD_TOKEN, SUB2_EXPIRED_TOKEN,
                           SUB2_FORGED_ROLE_TOKEN, SUB2_INACTIVE_TOKEN, SUB2_RENEWED_TOKEN,
                           SUB2_TOKEN, SUB2_USER_TOKEN, UPSTREAM_KEYS, embedded_path, request_json)


NAME_WITH_HTML = '试验 <img src=x onerror=window.fixtureXSS=1> & "A"'
ADDED_KEY = "fixture-openai-only-browser-added-key"


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def key_row(page, key_id):
    return page.locator("#key-list .key-row").filter(
        has=page.locator('[data-key-id="' + key_id + '"]'))


def assert_no_overflow(frame):
    dimensions = frame.locator("html").evaluate("""root => ({
        viewport: root.clientWidth,
        document: root.scrollWidth,
        body: document.body.scrollWidth
    })""")
    check(max(dimensions["document"], dimensions["body"]) <= dimensions["viewport"] + 1,
          "The document overflows horizontally: " + json.dumps(dimensions))


def assert_memory_only(frame):
    check(frame.locator("html").evaluate("() => sessionStorage.length === 0 && localStorage.length === 0"),
          "The page persisted a Sub2API session in browser storage")
    check(frame.locator("html").evaluate("() => !location.hash && !new URLSearchParams(location.search).has('token')"),
          "The page retained a session token in its URL")


def detail_values(page):
    return page.locator("#call-details").evaluate("""list => {
        const values = {};
        for (const term of list.querySelectorAll('dt')) {
            values[term.textContent] = term.nextElementSibling.textContent;
        }
        return values;
    }""")


def check_response_metadata(page, fixture, output):
    fixture.audit(EMPTY_MARKER_INPUT)
    fixture.audit(INVALID_MARKER_INPUT, expected=502)
    fixture.audit(REFUSAL_INPUT, expected=400)
    page.locator("#refresh-button").click()
    expect(page.locator("#metric-requests")).to_have_text("8")
    expect(page.locator("#metric-request-detail")).to_have_text("成功 5 · 失败 3")
    expect(page.locator("#metric-tokens")).to_have_text("191")
    results = page.locator("#result-filter")
    rows = page.locator("#records-body tr")
    results.select_option("failure")
    expect(rows).to_have_count(3)
    results.select_option("other-error")
    expect(rows).to_have_count(2)
    malformed = rows.filter(has_text="upstream_invalid_answers")
    expect(malformed.locator('[data-label="Token"]')).to_have_text("—")
    malformed.locator("button").click()
    expect(page.locator("#detail-refusal")).to_be_hidden()
    expect(page.locator("#diagnostic-list")).to_contain_text("字段格式异常")
    expect(page.locator("#diagnostic-list")).to_contain_text("object")
    details = detail_values(page)
    check(details["Token 用量"] == "格式无效" and details["输入 Token"] == "—", "Invalid usage looked billable")
    page.locator("#detail-dialog-done").click()
    results.select_option("success")
    expect(rows).to_have_count(5)
    placeholder = rows.filter(has=page.locator('[data-label="Token"]').filter(has_text="—"))
    expect(placeholder).to_have_count(1)
    placeholder.locator("button").click()
    details = detail_values(page)
    check(details["Token 用量"] == "未报告" and details["有效回答数"] == "1" and details["拒答题数"] == "0",
          "A false placeholder was mistaken for a refusal, or missing token usage became zero")
    expect(page.locator("#diagnostic-list")).to_contain_text("未标记拒答")
    expect(page.locator("#diagnostic-list")).to_contain_text("含 probability")
    page.locator("#detail-dialog-done").click()
    results.select_option("refusal")
    expect(rows).to_have_count(1)
    expect(rows.locator(".badge")).to_have_text("拒答 · 400")
    expect(rows.locator('[data-label="Token"]')).to_have_text("23")
    rows.locator("button").click()
    expect(page.locator("#detail-refusal")).to_be_visible()
    details = detail_values(page)
    check(details["上游请求 ID"] == "fixture-upstream-10" and details["上游状态"] == "200"
          and details["适配器状态"] == "400" and details["错误代码"] == "upstream_refusal",
          "Adapter refusal status and upstream metadata were not distinguished")
    check(details["输入 Token"] == "23" and details["输出 Token"] == "0"
          and details["有效回答数"] == "0" and details["拒答题数"] == "1", "Refusal counts or reported usage lost")
    for label in ("custom", "明确拒答", "type=refusal", "string", "非空标记", "无 probability"):
        expect(page.locator("#diagnostic-list")).to_contain_text(label)
    page.screenshot(path=str(output / "refusal-details.png"))
    page.keyboard.press("Escape")
    expect(rows.locator("button")).to_be_focused()

    # Replay the old 502 representation in the browser only. The adapter's
    # current 400 response and all server-side counters stay unchanged.
    def legacy_snapshot(route):
        response = route.fetch()
        snapshot = response.json()
        old = next(call for call in snapshot["recent"] if call["error_code"] == "upstream_refusal")
        for field in ("upstream_request_id", "usage_status", "diagnostics"):
            old.pop(field, None)
        old.update(status_code=502, input_tokens=0, output_tokens=0, answered_count=0, refusal_count=0)
        route.fulfill(response=response, json=snapshot)

    page.route("**/admin/api/state", legacy_snapshot, times=1)
    page.locator("#refresh-button").click()
    expect(rows.locator(".badge")).to_have_text("拒答 · 502")
    expect(rows.locator('[data-label="Token"]')).to_have_text("—")
    rows.locator("button").click()
    expect(page.locator("#diagnostics")).to_be_hidden()
    details = detail_values(page)
    check(details["上游请求 ID"] == "—" and details["输入 Token"] == "—" and details["拒答题数"] == "—",
          "Legacy refusal exposed stale or invented data")
    page.locator("#detail-dialog-done").click()
    results.select_option("")


def exercise(page, context, fixture, output, diagnostics):
    base = fixture.base_url
    destination = base + PREFIX + "/admin/?theme=light&user_id=1&role=admin#private"
    response = page.goto(destination)
    expect(page.locator("#login-view")).to_be_visible()
    expect(page).to_have_url(base + PREFIX + "/admin/?theme=light")
    check(response is not None and response.status == 200, "The management page must serve HTML")
    csp = response.headers.get("content-security-policy", "")
    check("frame-ancestors 'self'" in csp and "script-src 'self'" in csp and "'unsafe-inline'" not in csp,
          "The test must run with the real management CSP")
    check(response.headers.get("x-frame-options") == "SAMEORIGIN", "Same-origin embedding protection missing")
    expect(page.locator("#dashboard-view")).to_be_hidden()
    check(not any(item["path"].startswith(PREFIX + "/admin/api/") for item in diagnostics["requests"]),
          "Untrusted role/user_id parameters initiated management authentication")
    expect(page.locator("#login-view")).to_contain_text("Sub2API")
    expect(page.locator("#admin-key, #login-form, #login-submit")).to_have_count(0)
    request_json(base, PREFIX + "/admin/api/state?token=" + SUB2_TOKEN + "&role=admin&user_id=1", expected=401)
    request_json(base, PREFIX + "/admin/api/state", token=ADAPTER_KEY, expected=401)
    assert_memory_only(page)
    for label, token, expected_status in (("ordinary user", SUB2_USER_TOKEN, 403),
                                           ("forged admin claim", SUB2_FORGED_ROLE_TOKEN, 403),
                                           ("expired JWT", SUB2_EXPIRED_TOKEN, 401),
                                           ("invalid signature", SUB2_BAD_TOKEN, 401),
                                           ("inactive user", SUB2_INACTIVE_TOKEN, 401)):
        with page.expect_response(lambda response: urlsplit(response.url).path == PREFIX + "/admin/api/state") as result:
            page.goto(base + embedded_path(token))
        check(result.value.status == expected_status, label + " received the wrong authorization result")
        expect(page.locator("#login-error")).to_be_visible()
        expect(page.locator("#dashboard-view")).to_be_hidden()
        assert_memory_only(page)
        expect(page).to_have_url(base + PREFIX + "/admin/?theme=light")
    check(fixture.state()["totals"]["requests"] == 0, "Failed management login must not count as an audit")
    page.goto(base + embedded_path(slash=False) + "#private")
    expect(page.locator("#dashboard-view")).to_be_visible()
    expect(page).to_have_url(base + PREFIX + "/admin/?theme=light")
    expect(page.locator("#main-content")).to_be_focused()
    expect(page.locator("#key-count")).to_have_text("3")
    expect(page.locator("#metric-requests")).to_have_text("0")
    assert_memory_only(page)
    diagnostics["checks"].append("passwordless query-token login, online role/status/signature/expiry checks, fake role isolation, URL cleanup, memory-only token, real CSP")

    # Native dialog keyboard operation and focus restoration, before mutations.
    page.locator("#add-key-button").click()
    expect(page.locator("#key-dialog")).to_be_visible()
    expect(page.locator("#key-name")).to_be_focused()
    page.keyboard.press("Shift+Tab")
    check(page.locator("#key-dialog").evaluate("dialog => dialog.contains(document.activeElement)"),
          "Keyboard focus escaped a modal dialog")
    page.keyboard.press("Escape")
    expect(page.locator("#key-dialog")).not_to_be_visible()
    expect(page.locator("#add-key-button")).to_be_focused()

    page.locator("#add-key-button").click()
    page.locator("#key-name").fill(NAME_WITH_HTML)
    page.locator("#key-secret").fill(ADDED_KEY)
    page.locator("#key-dialog-submit").click()
    expect(page.locator("#key-dialog")).not_to_be_visible()
    expect(page.locator("#key-count")).to_have_text("4")
    added = next(key for key in fixture.state()["keys"] if key["name"] == NAME_WITH_HTML)
    row = key_row(page, added["id"])
    expect(row.locator(".key-name")).to_have_text(NAME_WITH_HTML)
    expect(page.locator("#key-list img")).to_have_count(0)
    check(page.evaluate("typeof window.fixtureXSS === 'undefined'"), "Key name was executed as HTML")
    expect(page.locator("#key-secret")).to_have_value("")
    row.locator('[data-action="toggle"]').click()
    expect(row.locator(".key-state-cell .badge")).to_have_text("已停用")
    check(not next(key for key in fixture.state()["keys"] if key["id"] == added["id"])["enabled"],
          "Disable button did not change the real manager")
    row.locator('[data-action="toggle"]').click()
    expect(row.locator(".key-state-cell .badge")).to_have_text("可用")
    row.locator('[data-action="delete"]').click()
    expect(page.locator("#key-dialog-cancel")).to_be_focused()
    page.locator("#key-dialog-cancel").click()
    expect(row).to_be_visible()
    check(any(key["id"] == added["id"] for key in fixture.state()["keys"]),
          "Cancel must not delete a key")
    row.locator('[data-action="delete"]').click()
    expect(page.locator("#key-dialog-description")).to_contain_text(NAME_WITH_HTML)
    page.locator("#key-dialog-submit").click()
    expect(page.locator("#key-count")).to_have_text("3")
    expect(row).to_have_count(0)
    check(not any(key["id"] == added["id"] for key in fixture.state()["keys"]),
          "Confirmed deletion did not reach the real manager")
    diagnostics["checks"].append("add with literal HTML name, no XSS, enable/disable, cancel/confirm delete, modal Escape/focus")

    # A real audit becomes visible through the shipped 10-second refresh timer.
    fixture.audit()
    expect(page.locator("#metric-requests")).to_have_text("1", timeout=16000)
    page.locator("#auto-refresh-button").click()
    expect(page.locator("#auto-refresh-button")).to_have_attribute("aria-pressed", "true")
    fixture.audit()
    page.wait_for_timeout(10500)  # Cross the real refresh interval without altering production timers.
    expect(page.locator("#metric-requests")).to_have_text("1")
    page.locator("#auto-refresh-button").click()
    expect(page.locator("#metric-requests")).to_have_text("2")
    _, success_headers = fixture.exercise_failover()
    request_id = success_headers["X-Request-Id"] if "X-Request-Id" in success_headers else success_headers["X-Request-ID"]
    page.locator("#refresh-button").click()
    expect(page.locator("#metric-requests")).to_have_text("5")
    expect(page.locator("#records-body tr")).to_have_count(5)
    expect(key_row(page, "key_1").locator(".key-state-cell .badge")).to_have_text("冷却中")
    expect(key_row(page, "key_2").locator(".key-state-cell .badge")).to_have_text("认证失败")
    expect(key_row(page, "key_3").locator(".key-state-cell .badge")).to_have_text("可用")
    page.locator("#result-filter").select_option("failure")
    expect(page.locator("#records-body tr")).to_have_count(1)
    page.locator("#key-filter").select_option("key_1")
    expect(page.locator("#records-empty")).to_be_visible()
    page.locator("#key-filter").select_option("key_2")
    expect(page.locator("#records-body tr")).to_have_count(1)
    expect(page.locator("#records-body .badge")).to_have_text("失败 · 400")
    page.locator("#records-body button").click()
    details = detail_values(page)
    check(details["上游状态"] == "422" and details["适配器状态"] == "400",
          "An upstream input error lost its original status or was mistaken for a refusal")
    page.locator("#detail-dialog-done").click()
    page.locator("#result-filter").select_option("success")
    expect(page.locator("#records-body .badge")).to_have_text("成功 · 200")
    page.locator("#key-filter").select_option("key_3")
    expect(page.locator("#records-body tr")).to_have_count(1)
    page.locator("#records-body button").click()
    expect(page.locator("#detail-dialog")).to_be_visible()
    expect(page.locator("#detail-dialog-done")).to_be_focused()
    details = detail_values(page)
    check(details["请求 ID"] == request_id and details["模型"] == MODEL, "Call details are not real adapter metadata")
    check(details["上游请求 ID"] == "fixture-upstream-7", "Failover did not record the final upstream attempt")
    check(details["输入 Token"] == "37" and details["输出 Token"] == "5", "Real upstream token usage missing")
    check(details["缓存读取 Token"] == "3" and details["缓存写入 Token"] == "1", "Cached token usage missing")
    check(details["问题数量"] == "1" and details["上游状态"] == "200", "Real question/status metadata missing")
    page.screenshot(path=str(output / "call-details.png"), full_page=True)
    page.keyboard.press("Escape")
    expect(page.locator("#detail-dialog")).not_to_be_visible()
    expect(page.locator("#records-body button")).to_be_focused()
    page.locator("#key-filter").select_option("")
    page.locator("#result-filter").select_option("")
    snapshot = fixture.state()
    check(snapshot["totals"]["requests"] == 5 and snapshot["totals"]["successes"] == 4,
          "Management polling, CRUD or upstream failover changed audit totals")
    check_response_metadata(page, fixture, output)
    snapshot = fixture.state()
    serialized = json.dumps(snapshot)
    for private in [SUB2_TOKEN, SUB2_RENEWED_TOKEN, ADAPTER_KEY, *UPSTREAM_KEYS, ADDED_KEY, AUDIT_TEXT, AUDIT_RULE,
                    RATE_LIMIT_INPUT, AUTH_FAILURE_INPUT, BAD_INPUT, REFUSAL_TEXT, REFUSAL_INPUT,
                    EMPTY_MARKER_INPUT, INVALID_MARKER_INPUT, "fixture_policy"]:
        check(private not in serialized, "A credential or audit text leaked into management metadata")
        check(private not in page.locator("body").text_content(), "A credential or audit text leaked into the UI")
    (output / "snapshot.json").write_text(json.dumps(snapshot, ensure_ascii=False, indent=2), encoding="utf-8")
    diagnostics["checks"].append("automatic/manual refresh and pause, filters, 429/401 failover, 422 mapped to 400, final attempt details, private metadata")
    diagnostics["checks"].append("real 400 refusal, malformed/empty markers, valid zero, invalid/missing usage, historical 502 replay")

    # Each navigation receives a fresh parent handoff: no browser storage is used.
    # Themes must work at both widths with actual layout measurements.
    for width, height in ((1440, 1000), (375, 812)):
        page.set_viewport_size({"width": width, "height": height})
        for theme in ("light", "dark"):
            page.goto(base + embedded_path(theme=theme))
            expect(page.locator("#dashboard-view")).to_be_visible()
            expect(page.locator("html")).to_have_attribute("data-theme", theme)
            expect(page.locator("#metric-requests")).to_have_text("8")
            page.evaluate("document.fonts.ready")
            assert_no_overflow(page)
            assert_memory_only(page)
            page.screenshot(path=str(output / f"dashboard-{width}-{theme}.png"), full_page=True)
            if width == 375 and theme == "dark":
                page.locator("#records-body tr").filter(has_text="upstream_refusal").locator("button").click()
                expect(page.locator("#detail-result")).to_have_text("拒答 · 400")
                page.locator("#diagnostic-list").scroll_into_view_if_needed()
                for selector in ("#detail-dialog", "#detail-content"):
                    check(page.locator(selector).evaluate("node => node.scrollWidth <= node.clientWidth + 1"),
                          "Mobile refusal diagnostics overflow " + selector)
                page.screenshot(path=str(output / "refusal-details-375-dark.png"))
                page.locator("#detail-dialog-done").click()

    # Reproduce Sub2API's same-origin iframe, including its added URL parameters.
    page.set_viewport_size({"width": 1440, "height": 1000})
    page.goto(base + "/harness?theme=dark")
    frame = page.frame_locator("#admin-frame")
    expect(frame.locator("#dashboard-view")).to_be_visible()
    expect(frame.locator("html")).to_have_attribute("data-theme", "dark")
    check(frame.locator("html").evaluate("() => location.pathname + location.search") == PREFIX + "/admin/?theme=dark",
          "Iframe query credentials or proxy prefix were not handled correctly")
    assert_no_overflow(frame)
    page.screenshot(path=str(output / "iframe-1440-dark.png"), full_page=True)
    page.set_viewport_size({"width": 375, "height": 812})
    assert_no_overflow(frame)
    page.screenshot(path=str(output / "iframe-375-dark.png"), full_page=True)

    # Changes to the real identity backend must affect the very next request.
    frame.locator("#auto-refresh-button").click()
    expect(frame.locator("#auto-refresh-button")).to_have_attribute("aria-pressed", "true")
    fixture.auth.set_user(1, role="user")
    try:
        with page.expect_response(lambda response: urlsplit(response.url).path == PREFIX + "/admin/api/state") as result:
            frame.locator("#refresh-button").click()
        check(result.value.status == 403, "Admin demotion was hidden by an authorization cache")
        expect(frame.locator("#login-error")).to_be_visible()
        expect(frame.locator("#dashboard-view")).to_be_hidden()
        assert_memory_only(frame)
    finally:
        fixture.auth.set_user(1, role="admin")

    # Sub2API's computed iframe src changes when its auth store rotates the token.
    # Replace src from the parent, rather than exposing storage or a new message API.
    page.locator("#admin-frame").evaluate("(frame, source) => { frame.src = source; }",
                                          embedded_path(SUB2_RENEWED_TOKEN, "dark"))
    expect(frame.locator("#dashboard-view")).to_be_visible()
    with fixture.auth.lock:
        check(fixture.auth.calls[-1]["session"] == "fixture-renewed-session",
              "The iframe did not validate the parent's renewed token")
    assert_memory_only(frame)

    frame.locator("#auto-refresh-button").click()
    expect(frame.locator("#auto-refresh-button")).to_have_attribute("aria-pressed", "true")
    fixture.auth.set_user(1, status="disabled")
    try:
        with page.expect_response(lambda response: urlsplit(response.url).path == PREFIX + "/admin/api/state") as result:
            frame.locator("#refresh-button").click()
        check(result.value.status == 401, "Session invalidation did not clear the active management session")
        expect(frame.locator("#login-view")).to_be_visible()
        expect(frame.locator("#dashboard-view")).to_be_hidden()
        assert_memory_only(frame)
    finally:
        fixture.auth.set_user(1, status="active")
    frame.locator("#auth-return-button").click()
    frame = page.frame_locator("#admin-frame")
    expect(frame.locator("#dashboard-view")).to_be_visible()

    frame.locator("#logout-button").click()
    expect(frame.locator("#login-view")).to_be_visible()
    assert_memory_only(frame)
    expect(frame.locator("#auth-return-button")).to_be_visible()
    page.goto(base + embedded_path(theme="light"))
    expect(page.locator("#dashboard-view")).to_be_visible()
    before_reload = fixture.auth.count()
    page.reload()
    expect(page.locator("#login-view")).to_be_visible()
    expect(page.locator("#login-view")).to_contain_text("Sub2API")
    expect(page.locator("#dashboard-view")).to_be_hidden()
    check(fixture.auth.count() == before_reload, "Standalone reload recovered an old session outside memory")
    assert_memory_only(page)
    assert_no_overflow(page)
    page.screenshot(path=str(output / "open-from-sub2api-375-light.png"), full_page=True)
    diagnostics["checks"].append("375/1440 light/dark screenshots, iframe, immediate demotion and invalidation, parent token renewal, logout, standalone reload requires Sub2API")

    for request in diagnostics["requests"]:
        if request["resource_type"] in ("fetch", "xhr"):
            check(request["path"].startswith(PREFIX + "/admin/api/"), "API requests escaped the proxy prefix")
            check(not request["query"], "API requests retained Sub2API query credentials")
    check(not diagnostics["external_requests"], "The management UI requested an external resource")
    check(not diagnostics["errors"], "Unexpected browser console/page errors: " + json.dumps(diagnostics["errors"]))
    check(not diagnostics["csp_violations"], "The production CSP blocked UI behavior")
    check(not diagnostics["credential_storage"], "A Sub2API token was written to browser storage")
    check(fixture.state()["totals"]["requests"] == 8, "Management and login actions were counted as audit calls")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path)
    parser.add_argument("--artifacts", default=Path("artifacts/admin-ui"), type=Path)
    args = parser.parse_args()
    output = args.artifacts.resolve()
    output.mkdir(parents=True, exist_ok=True)
    diagnostics = {"checks": [], "errors": [], "csp_violations": [], "credential_storage": [],
                   "requests": [], "external_requests": []}
    success = False
    with Fixture(args.binary, artifacts=output) as fixture, sync_playwright() as playwright:
        browser = playwright.chromium.launch(headless=True)
        context = browser.new_context(viewport={"width": 1440, "height": 1000}, locale="zh-CN", timezone_id="Asia/Shanghai")
        context.tracing.start(screenshots=True, snapshots=True, sources=True)
        context.expose_binding("recordFixtureCSP", lambda _source, value: diagnostics["csp_violations"].append(value))
        context.expose_binding("recordFixtureCredentialStorage", lambda _source, value: diagnostics["credential_storage"].append(value))
        context.add_init_script("""document.addEventListener('securitypolicyviolation', event => {
            window.recordFixtureCSP({directive: event.effectiveDirective, blocked: event.blockedURI});
        });
        const fixtureSetItem = Storage.prototype.setItem;
        Storage.prototype.setItem = function(key, value) {
            if (/eyJ[A-Za-z0-9_-]*\\.[A-Za-z0-9_-]+\\.[A-Za-z0-9_-]+/.test(String(value))) {
                window.recordFixtureCredentialStorage({key: String(key)});
            }
            return fixtureSetItem.call(this, key, value);
        };""")
        page = context.new_page()
        page.set_default_timeout(8000)

        def observe_request(request):
            parsed = urlsplit(request.url)
            if parsed.scheme in ("http", "https") and parsed.netloc != urlsplit(fixture.base_url).netloc:
                diagnostics["external_requests"].append(parsed.netloc + parsed.path)
            diagnostics["requests"].append({"method": request.method, "path": parsed.path,
                                            "query": bool(parsed.query), "resource_type": request.resource_type})

        def observe_console(message):
            if message.type != "error":
                return
            # Chromium reports the deliberate rejected sessions as a console
            # resource error. Do not suppress CSP errors or unrelated failures.
            if (re.search(r"Failed to load resource:.*\b(?:401|403)\b", message.text)
                    and urlsplit(message.location.get("url", "")).path == PREFIX + "/admin/api/state"):
                return
            diagnostics["errors"].append({"kind": "console", "text": message.text})

        page.on("request", observe_request)
        page.on("console", observe_console)
        page.on("pageerror", lambda error: diagnostics["errors"].append({"kind": "pageerror", "text": str(error)}))
        try:
            exercise(page, context, fixture, output, diagnostics)
            success = True
        except BaseException:
            diagnostics["failure"] = traceback.format_exc()
            try:
                page.screenshot(path=str(output / "failure.png"), full_page=True, timeout=5000)
            except Exception as error:
                diagnostics["screenshot_error"] = str(error)
            raise
        finally:
            diagnostics["passed"] = success
            (output / "report.json").write_text(json.dumps(diagnostics, ensure_ascii=False, indent=2), encoding="utf-8")
            context.tracing.stop(path=str(output / "trace.zip"))
            context.close()
            browser.close()
    print("Management browser acceptance passed. Screenshots and diagnostics: " + str(output))


if __name__ == "__main__":
    main()
