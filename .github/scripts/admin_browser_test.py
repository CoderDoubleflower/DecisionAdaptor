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

from admin_fixture import (ADAPTER_KEY, ADMIN_KEY, AUDIT_RULE, AUDIT_TEXT,
                           AUTH_FAILURE_INPUT, Fixture, MODEL, PREFIX,
                           RATE_LIMIT_INPUT, SUB2_TOKEN, UPSTREAM_KEYS, request_json)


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


def login(frame, token=ADMIN_KEY):
    frame.locator("#admin-key").fill(token)
    frame.locator("#login-submit").click()
    expect(frame.locator("#dashboard-view")).to_be_visible()


def detail_values(page):
    return page.locator("#call-details").evaluate("""list => {
        const values = {};
        for (const term of list.querySelectorAll('dt')) {
            values[term.textContent] = term.nextElementSibling.textContent;
        }
        return values;
    }""")


def exercise(page, context, fixture, output, diagnostics):
    base = fixture.base_url
    destination = base + PREFIX + "/admin?theme=light&token=" + SUB2_TOKEN + "&user_id=42#private"
    response = page.goto(destination)
    expect(page.locator("#login-view")).to_be_visible()
    expect(page).to_have_url(base + PREFIX + "/admin/?theme=light")
    check(response is not None and response.status == 200, "The prefix redirect must resolve to HTML")
    csp = response.headers.get("content-security-policy", "")
    check("frame-ancestors 'self'" in csp and "script-src 'self'" in csp and "'unsafe-inline'" not in csp,
          "The test must run with the real management CSP")
    check(response.headers.get("x-frame-options") == "SAMEORIGIN", "Same-origin embedding protection missing")
    expect(page.locator("#dashboard-view")).to_be_hidden()
    check(not any(item["path"].startswith(PREFIX + "/admin/api/") for item in diagnostics["requests"]),
          "A Sub2API query token must not initiate management authentication")
    request_json(base, PREFIX + "/admin/api/state?token=" + ADMIN_KEY, expected=401)
    request_json(base, PREFIX + "/admin/api/state", token=ADAPTER_KEY, expected=401)
    page.locator("#admin-key").fill(SUB2_TOKEN)
    page.locator("#admin-key").press("Tab")
    expect(page.locator("#login-submit")).to_be_focused()
    page.keyboard.press("Enter")
    expect(page.locator("#login-error")).to_be_visible()
    expect(page.locator("#dashboard-view")).to_be_hidden()
    expect(page.locator("#admin-key")).to_be_focused()
    check(fixture.state()["totals"]["requests"] == 0, "Failed management login must not count as an audit")
    login(page)
    expect(page.locator("#main-content")).to_be_focused()
    expect(page.locator("#key-count")).to_have_text("3")
    expect(page.locator("#metric-requests")).to_have_text("0")
    expect(page.locator("#admin-key")).to_have_value("")
    diagnostics["checks"].append("prefix redirect, query credential isolation, wrong/right login, keyboard focus, real CSP")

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
    fixture.audit(RATE_LIMIT_INPUT, expected=429)
    fixture.audit(AUTH_FAILURE_INPUT, expected=502)
    _, success_headers = fixture.audit()
    request_id = success_headers["X-Request-Id"] if "X-Request-Id" in success_headers else success_headers["X-Request-ID"]
    page.locator("#refresh-button").click()
    expect(page.locator("#metric-requests")).to_have_text("5")
    expect(page.locator("#records-body tr")).to_have_count(5)
    expect(key_row(page, "key_1").locator(".key-state-cell .badge")).to_have_text("冷却中")
    expect(key_row(page, "key_2").locator(".key-state-cell .badge")).to_have_text("认证失败")
    expect(key_row(page, "key_3").locator(".key-state-cell .badge")).to_have_text("可用")
    page.locator("#result-filter").select_option("failure")
    expect(page.locator("#records-body tr")).to_have_count(2)
    page.locator("#key-filter").select_option("key_2")
    expect(page.locator("#records-body tr")).to_have_count(1)
    expect(page.locator("#records-body")).to_contain_text("502")
    page.locator("#result-filter").select_option("success")
    expect(page.locator("#records-empty")).to_be_visible()
    page.locator("#key-filter").select_option("key_3")
    expect(page.locator("#records-body tr")).to_have_count(1)
    page.locator("#records-body button").click()
    expect(page.locator("#detail-dialog")).to_be_visible()
    expect(page.locator("#detail-dialog-done")).to_be_focused()
    details = detail_values(page)
    check(details["请求 ID"] == request_id and details["模型"] == MODEL, "Call details are not real adapter metadata")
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
    check(snapshot["totals"]["requests"] == 5 and snapshot["totals"]["successes"] == 3,
          "Management polling or CRUD changed audit totals")
    serialized = json.dumps(snapshot)
    for private in [ADMIN_KEY, ADAPTER_KEY, *UPSTREAM_KEYS, ADDED_KEY, AUDIT_TEXT, AUDIT_RULE]:
        check(private not in serialized, "A credential or audit text leaked into management metadata")
    (output / "snapshot.json").write_text(json.dumps(snapshot, ensure_ascii=False, indent=2), encoding="utf-8")
    diagnostics["checks"].append("real automatic/manual refresh and pause, filters, 200/429/401 state, real call details, private metadata")

    # Existing session state is reused after navigation; query-selected theme must
    # work at both widths, with real layout measurements rather than CSS guesses.
    for width, height in ((1440, 1000), (375, 812)):
        page.set_viewport_size({"width": width, "height": height})
        for theme in ("light", "dark"):
            page.goto(base + PREFIX + "/admin/?theme=" + theme)
            expect(page.locator("#dashboard-view")).to_be_visible()
            expect(page.locator("html")).to_have_attribute("data-theme", theme)
            expect(page.locator("#metric-requests")).to_have_text("5")
            page.evaluate("document.fonts.ready")
            assert_no_overflow(page)
            page.screenshot(path=str(output / f"dashboard-{width}-{theme}.png"), full_page=True)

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
    frame.locator("#logout-button").click()
    expect(frame.locator("#login-view")).to_be_visible()
    expect(frame.locator("#admin-key")).to_be_focused()
    check(frame.locator("html").evaluate("() => sessionStorage.length") == 0,
          "Logout left management credentials in tab storage")
    page.reload()
    expect(page.frame_locator("#admin-frame").locator("#login-view")).to_be_visible()
    page.goto(base + PREFIX + "/admin/?theme=light")
    expect(page.locator("#login-view")).to_be_visible()
    assert_no_overflow(page)
    page.screenshot(path=str(output / "login-375-light.png"), full_page=True)
    diagnostics["checks"].append("375/1440 light/dark screenshots, no horizontal overflow, same-origin iframe, logout/session clearing")

    for request in diagnostics["requests"]:
        if request["resource_type"] in ("fetch", "xhr"):
            check(request["path"].startswith(PREFIX + "/admin/api/"), "API requests escaped the proxy prefix")
            check(not request["query"], "API requests retained Sub2API query credentials")
    check(not diagnostics["external_requests"], "The management UI requested an external resource")
    check(not diagnostics["errors"], "Unexpected browser console/page errors: " + json.dumps(diagnostics["errors"]))
    check(not diagnostics["csp_violations"], "The production CSP blocked UI behavior")
    check(fixture.state()["totals"]["requests"] == 5, "Management and login actions were counted as audit calls")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path)
    parser.add_argument("--artifacts", default=Path("artifacts/admin-ui"), type=Path)
    args = parser.parse_args()
    output = args.artifacts.resolve()
    output.mkdir(parents=True, exist_ok=True)
    diagnostics = {"checks": [], "errors": [], "csp_violations": [], "requests": [], "external_requests": []}
    success = False
    with Fixture(args.binary, artifacts=output) as fixture, sync_playwright() as playwright:
        browser = playwright.chromium.launch(headless=True)
        context = browser.new_context(viewport={"width": 1440, "height": 1000}, locale="zh-CN", timezone_id="Asia/Shanghai")
        context.tracing.start(screenshots=True, snapshots=True, sources=True)
        context.expose_binding("recordFixtureCSP", lambda _source, value: diagnostics["csp_violations"].append(value))
        context.add_init_script("""document.addEventListener('securitypolicyviolation', event => {
            window.recordFixtureCSP({directive: event.effectiveDirective, blocked: event.blockedURI});
        });""")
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
            # Chromium reports the deliberate bad-login HTTP 401 as a console
            # resource error. Do not suppress CSP errors or unrelated failures.
            if (re.search(r"Failed to load resource:.*\b401\b", message.text)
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
