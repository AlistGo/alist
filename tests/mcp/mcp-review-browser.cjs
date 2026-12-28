// Invoked by mcp-upgrade.ps1 -ReviewBrowser with disposable SQLite test data.
const { chromium } = require("playwright-core")
const assert = require("node:assert/strict")
const { readFileSync } = require("node:fs")
let step = "reading test data"

async function run() {
  const { base, token, decline, accept, folder } = JSON.parse(readFileSync(0, "utf8"))
  assert.match(base, /^http:\/\/127\.0\.0\.1:\d+$/)
  assert.equal(folder, "/Local/review")
  assert.ok(token && decline && accept && decline !== accept)
  step = "launching browser"
  const browser = await chromium.launch({
    channel: process.env.MCP_TEST_BROWSER || "msedge",
    headless: true,
  })
  try {
    const page = await browser.newPage({ locale: "zh-CN", serviceWorkers: "block" })
    page.setDefaultTimeout(8000)
    let decisions = 0
    await page.route("**/*", (route) => {
      const request = route.request()
      const url = new URL(request.url())
      if (url.origin !== base) return route.abort()
      if (request.method() === "POST" && /\/plans\/[^/]+\/(approve|reject)$/.test(url.pathname)) {
        decisions++
        if (!(url.pathname.endsWith("/" + decline + "/reject") ||
              url.pathname.endsWith("/" + accept + "/approve")) ||
            url.searchParams.get("operation") !== "rename") return route.abort()
      }
      return route.continue()
    })
    await page.addInitScript(({ base, token }) => {
      if (location.origin === base) localStorage.setItem("token", token)
    }, { base, token })
    const reviews = page.locator(".mcp-reviews")
    const approve = reviews.getByRole("button", { name: /批准并执行|Approve/i })
    const reject = reviews.getByRole("button", { name: /拒绝|Reject/i })
    async function open(id, source, target) {
      step = "opening the task center"
      await page.goto(base + "/@manage/mcp", { waitUntil: "domcontentloaded" })
      await page.getByRole("button", { name: /任务中心|Task center|Review tasks/i }).first().click()
      step = "opening pending task"
      const row = reviews.locator('.mcp-task-row[data-task="' + id + '"]')
      await row.locator('[data-group="pending"]').waitFor()
      await row.click()
      step = "checking source and target in the review"
      await approve.waitFor()
      const body = await reviews.innerText()
      assert.ok(body.includes(folder + "/" + source) && body.includes(folder + "/" + target))
    }
    async function confirm(source, target, allow) {
      step = "checking the rename confirmation"
      const event = page.waitForEvent("dialog")
      const click = approve.click()
      const dialog = await event
      const paths = folder + "/" + source + " → " + folder + "/" + target
      const matches = dialog.type() === "confirm" && dialog.message().includes(paths)
      if (allow && matches) await dialog.accept()
      else await dialog.dismiss()
      await click
      assert.ok(matches)
    }
    const response = (id, action) => page.waitForResponse((res) =>
      res.request().method() === "POST" &&
      new URL(res.url()).pathname.endsWith("/plans/" + id + "/" + action))
    await open(decline, "first.txt", "rejected.txt")
    await confirm("first.txt", "rejected.txt", false)
    step = "rejecting the still pending task"
    assert.equal(decisions, 0)
    const rejected = response(decline, "reject")
    await reject.click()
    assert.equal((await (await rejected).json()).data.state, "rejected")
    await reject.waitFor({ state: "hidden" })
    await open(accept, "second.txt", "approved.txt")
    const approved = response(accept, "approve")
    await confirm("second.txt", "approved.txt", true)
    step = "checking execution receipt"
    assert.equal((await (await approved).json()).data.state, "queued")
    await approve.waitFor({ state: "hidden" })
    assert.equal(decisions, 2)
    console.log("PASS: task center paths, cancel without submit, reject, approve and queued receipt")
  } finally {
    await browser.close()
  }
}
run().catch((error) => {
  console.error("Review browser check failed while " + step + " (" + error.name + ")")
  process.exitCode = 1
})
