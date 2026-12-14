import { expect, test, type Page, type Route } from "@playwright/test";

function message(chat: string, text: string) {
  return { id: 1, device: "phone", owner_wxid: "self", chat_id: chat, direction: "recv", from_wxid: chat, to_wxid: "self", text, message_type: 1 };
}

async function openChats(page: Page) {
  await page.addInitScript(() => {
    localStorage.setItem("wgc_admin_password", "test");
    Object.assign(window, { EventSource: class extends EventTarget { close() {} } });
  });
  const contacts = ["A", "B"].map((wxid, id) => ({ id, device: "phone", owner_wxid: "self", wxid, remark: `Contact ${wxid}` }));
  await page.route("**/api/**", async (route) => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith("/modules/status")) {
      return route.fulfill({ json: { modules: [{ device: "phone", device_wxid: "self", account_generation: 1, runtime_status: "ready" }] } });
    }
    if (url.pathname.endsWith("/api-keys")) return route.fulfill({ json: { api_keys: [] } });
    if (url.pathname.endsWith("/module-contacts")) return route.fulfill({ json: { contacts } });
    if (url.pathname.endsWith("/messages")) {
      return route.fulfill({ json: { messages: url.searchParams.get("chat_id") === "A" ? [message("A", "initial A")] : [] } });
    }
    return route.fulfill({ status: 404, json: {} });
  });
  // Connect and the debounced refresh both load contacts. Only expose A on
  // the second snapshot, so its visible history marks the end of startup.
  await page.route((url) => url.pathname.endsWith("/module-contacts"),
    (route) => route.fulfill({ json: { contacts: [] } }), { times: 1 });
  await page.goto("/");
  await page.getByRole("checkbox", { name: "实时流和轮询刷新" }).uncheck();
  await page.getByRole("button", { name: "连接刷新", exact: true }).click();
  await expect(page.getByText("initial A")).toBeVisible();
  const pending: Route[] = [];
  await page.route((url) => url.pathname.endsWith("/messages") && url.searchParams.has("chat_id"), (route) => {
    pending.push(route);
  });
  return async (chat: string, refresh = false) => {
    const name = refresh ? "刷新消息" : `Contact ${chat}`;
    await page.getByRole("button", { name }).click();
    await expect.poll(() => pending.length).toBe(1);
    const route = pending.shift()!;
    const params = new URL(route.request().url()).searchParams;
    expect([params.get("device"), params.get("owner_wxid"), params.get("chat_id")]).toEqual(["phone", "self", chat]);
    return route;
  };
}

test("A → B clears history and draft before loading, fails privately, and retries only B", async ({ page }) => {
  const select = await openChats(page);
  const draft = page.getByPlaceholder("输入要发送到微信的文本").first();
  await draft.fill("A draft");
  const b = await select("B");
  await expect(page.getByText("正在加载消息…")).toBeVisible();
  await expect(page.getByText("initial A")).toHaveCount(0);
  await expect(draft).toHaveValue("");
  await b.fulfill({ status: 503, json: { message: "private upstream detail" } });
  await expect(page.getByRole("alert")).toContainText("消息加载失败");
  await expect(page.getByText(/initial A|private upstream detail/)).toHaveCount(0);
  await page.route((url) => url.pathname.endsWith("/messages") && url.searchParams.get("chat_id") === "B", (route) =>
    route.fulfill({ json: { messages: [
      message("B", "current B"), message("A", "wrong chat"),
      { ...message("B", "wrong owner"), owner_wxid: "other" },
      { ...message("B", "wrong device"), device: "other" },
      { ...message("B", "receipt"), raw_provider: "module_ack" }
    ] } }), { times: 1 });
  await page.getByRole("button", { name: "重试", exact: true }).click();
  await expect(page.getByText("current B")).toBeVisible();
  await expect(page.getByText(/initial A|wrong chat|wrong owner|wrong device|receipt/)).toHaveCount(0);
});

test("A → B → A ignores both a late success from A and an error from B", async ({ page }) => {
  const select = await openChats(page);
  const oldA = await select("A", true);
  const b = await select("B");
  const current = await select("A");
  await expect(page.getByText("initial A")).toHaveCount(0);
  await expect(page.getByText("正在加载消息…")).toBeVisible();
  await current.fulfill({ json: { messages: [message("A", "current A")] } });
  await expect(page.getByText("current A")).toBeVisible();
  const lateResponses = [b, oldA].map((route) => page.waitForEvent("requestfinished", (request) => request === route.request()));
  await b.fulfill({ status: 503, json: { message: "stale B" } });
  await oldA.fulfill({ json: { messages: [message("A", "stale A")] } });
  await Promise.all(lateResponses);
  await page.evaluate(() => new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done()))));
  await expect(page.getByText("current A")).toBeVisible();
  await expect(page.getByText(/stale A|stale B|消息加载失败/)).toHaveCount(0);
});
