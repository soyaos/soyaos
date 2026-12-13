const $ = (id) => document.getElementById(id);
const editor = $("editor");
const status = $("status");
let key = sessionStorage.getItem("soya-moon-admin") || "";
let drafts = [];

async function api(path, method = "GET", body, stream = false) {
  const response = await fetch("/moon/api/" + path, {
    method,
    headers: {
      Authorization: "Bearer " + key,
      "Content-Type": "application/json",
      Accept: stream ? "text/event-stream" : "application/json",
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (response.status === 204) return;
  if (stream && response.ok) return response;
  const data = await response.json();
  if (!response.ok) throw new Error(data.error || "Moon 请求失败");
  return data;
}

async function previewDraft(draft, message) {
  const answer = $("response");
  answer.textContent = "";
  answer.hidden = true;
  status.textContent = "试跑中，等待模型响应…";
  const response = await api("preview", "POST", { draft, message }, true);
  if (!response.body || !response.headers.get("content-type")?.startsWith("text/event-stream")) {
    await response.body?.cancel();
    throw new Error("Moon 未返回试跑流。");
  }
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  const output = document.createTextNode("");
  answer.appendChild(output);
  let buffer = "";
  try {
    for (;;) {
      const {done, value} = await reader.read();
      if (done) throw new Error("试跑流中断，请重试。");
      buffer += value;
      let end;
      while ((end = buffer.indexOf("\n\n")) >= 0) {
        const [event, data] = buffer.slice(0, end).split("\n");
        buffer = buffer.slice(end + 2);
        if (event === "event: done") {
          status.textContent = "";
          return;
        }
        if (event === "event: delta" && data?.startsWith("data: ")) {
          if (answer.hidden) status.textContent = "正在接收模型响应…";
          output.appendData(JSON.parse(data.slice(6)).content);
          answer.hidden = false;
        }
        if (event === "event: error" && data?.startsWith("data: ")) {
          throw new Error(JSON.parse(data.slice(6)).error || "试跑失败。");
        }
      }
      if (buffer.length > 768 << 10) throw new Error("试跑输出过大。");
    }
  } finally {
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

async function refresh() {
  const data = await api("drafts");
  drafts = data.drafts;
  const options = drafts.map((draft) => new Option(draft.name, draft.name));
  $("drafts").replaceChildren(new Option("新建 Agent", ""), ...options);
  $("drafts").value = editor.elements.name.value;
  $("published").replaceChildren();
  for (const pack of data.published) {
    const line = document.createElement("li");
    const button = document.createElement("button");
    button.textContent = "下载 " + pack.name + ".spk";
    button.addEventListener("click", () => run(button, async () => {
      const response = await fetch("/moon/api/artifacts/" + encodeURIComponent(pack.name), { headers: { Authorization: "Bearer " + key } });
      if (!response.ok) throw new Error("下载失败");
      const url = URL.createObjectURL(await response.blob());
      const link = document.createElement("a");
      link.href = url;
      link.download = pack.name + ".spk";
      link.click();
      setTimeout(() => URL.revokeObjectURL(url), 5000);
    }));
    line.append(button);
    $("published").append(line);
  }
  await refreshConnection();
}

async function refreshConnection() {
  const link = await api("connection");
  const toggle = $("toggle-connection");
  $("planet-status").textContent = !link.id ? "仅本地访问" :
    !link.enabled ? "已配对，远程连接已暂停" : link.online ? "Cloud 已连接" : "已配对，等待 Cloud 连接";
  toggle.hidden = !link.id;
  toggle.textContent = link.enabled ? "暂停远程连接" : "恢复远程连接";
  toggle.dataset.enable = String(!link.enabled);
  $("pair").hidden = Boolean(link.id);
  $("unlink").hidden = !link.id;
}

async function run(button, operation) {
  status.textContent = "";
  if (button) button.disabled = true;
  try { await operation(); }
  catch (error) { status.textContent = error.message; }
  finally { if (button) button.disabled = false; }
}

async function openWorkspace() {
  await refresh();
  await refreshNativeSchedule().catch(() => {});
  await refreshProduction().catch(() => {});
  sessionStorage.setItem("soya-moon-admin", key);
  $("unlock").hidden = true;
  $("workspace").hidden = false;
}

const productionParams = new URLSearchParams(location.search);
const productionForm = $("production-install");
productionForm.elements.project.value = productionParams.get("project") || "";
let productionRun;

async function refreshProduction() {
  const data = await api("production-source");
  $("production-source").hidden = false;
  productionForm.hidden = data.installed;
  $("production-installed").hidden = !data.installed;
  if (!data.installed) return;
  const { release, schedule } = data;
  $("production-release").textContent = [
    release.release, release.target, "源码 " + release.source_sha256, "产物 " + release.artifact_sha256,
  ].join(" · ");
  $("production-schedule").textContent = schedule.paused ? "调度已暂停" : "下次定时 " + schedule.next_at;
  productionRun = schedule.runs?.at(-1);
  $("production-last-run").textContent = productionRun
    ? [productionRun.id, productionRun.status, "模型调用 " + data.model_calls].join(" · ") : "";
  $("production-report").hidden = productionRun?.status !== "completed";
  $("production-pause").hidden = schedule.paused;
  $("production-resume").hidden = !schedule.paused || productionRun?.status === "delivery_unknown";
  $("production-resolve").hidden = productionRun?.status !== "delivery_unknown";
}

productionForm.addEventListener("submit", (event) => {
  event.preventDefault();
  run(event.submitter, async () => {
    const body = new FormData(productionForm);
    body.set("expected_moon", productionParams.get("moon") || "");
    status.textContent = "正在校验源码包、构建和预检…";
    const response = await fetch("/moon/api/production-source", { method: "POST", headers: { Authorization: "Bearer " + key }, body });
    const data = await response.json();
    if (!response.ok) throw new Error(data.error || "部署失败");
    productionForm.reset();
    await refreshProduction();
    status.textContent = "无投递预检通过。调度已安装并保持暂停。";
  });
});

for (const action of ["pause", "resume"]) {
  $("production-" + action).addEventListener("click", (event) => {
    if (action === "resume" && !confirm("旧调度已停止且没有在途运行，最近投递已核对。确认由这台 Moon 接管下一次定时？")) return;
    run(event.currentTarget, async () => {
      await api("production-source/" + action, "POST", {}, true);
      await refreshProduction();
    });
  });
}

$("production-refresh").addEventListener("click", (event) => run(event.currentTarget, refreshProduction));
$("production-resolve").addEventListener("submit", (event) => {
  event.preventDefault();
  const delivered = event.currentTarget.elements.delivered.value === "yes";
  run(event.submitter, async () => {
    await api("production-source/resolve", "POST", { id: productionRun.id, delivered }, true);
    await refreshProduction();
  });
});

for (const [id, kind] of [["production-preflight", "preflight"], ["production-report", "latest"]]) {
  $(id).addEventListener("click", (event) => run(event.currentTarget, async () => {
    const response = await fetch("/moon/api/production-source/report/" + kind, { headers: { Authorization: "Bearer " + key } });
    if (!response.ok) throw new Error("暂时没有可下载的报告。");
    const url = URL.createObjectURL(await response.blob());
    const link = document.createElement("a");
    link.href = url;
    link.download = kind + ".json";
    link.click();
    setTimeout(() => URL.revokeObjectURL(url), 5000);
  }));
}

async function refreshNativeSchedule() {
  const schedule = await api("native-schedule");
  $("native-schedule").hidden = false;
  $("native-move").hidden = schedule.standby;
  const ownership = schedule.standby ? "待命" : schedule.outgoing ? "源 Moon 已停止领取任务" : "本机持有执行权";
  $("native-ownership").textContent = ownership + " · 调度代次 " + schedule.generation;
}

$("native-move").addEventListener("input", () => {
  $("native-confirm").disabled = true;
  $("native-move-result").textContent = "";
});
$("native-move").addEventListener("submit", (event) => {
  event.preventDefault();
  const form = event.currentTarget;
  const action = event.submitter?.value || "check-target";
  const { url, key } = Object.fromEntries(new FormData(form));
  const result = $("native-move-result");
  for (const input of form.elements) input.disabled = true;
  result.textContent = action === "check-target" ? "正在执行无投递预检…" : "正在交接日程…";
  let checked = false;
  run(null, async () => {
    try {
      const target = await api("native-schedule/" + action, "POST", { url, key });
      if (action === "check-target") {
        checked = true;
        result.textContent = "预检通过 · " + target.platform + " · 构建 " + target.build.slice(0, 12);
      } else {
        form.elements.key.value = "";
        result.textContent = "交接完成。目标 Moon 已接管原日程和运行历史。";
      }
    } catch (error) {
      result.textContent = error.message;
    } finally {
      for (const input of form.elements) input.disabled = false;
      $("native-confirm").disabled = !checked;
      await refreshNativeSchedule().catch(() => {});
    }
  });
});

$("unlock").addEventListener("submit", (event) => {
  event.preventDefault();
  key = event.currentTarget.elements.key.value.trim();
  run(event.submitter, openWorkspace);
});
if (key) run(null, openWorkspace);
setInterval(() => { if (!$("workspace").hidden) refreshConnection().catch(() => {}); }, 7000);

$("drafts").addEventListener("change", (event) => {
  const draft = drafts.find((item) => item.name === event.target.value);
  for (const field of ["name", "description", "prompt"]) editor.elements[field].value = draft?.[field] || "";
});
editor.addEventListener("submit", (event) => {
  event.preventDefault();
  const action = event.submitter.value;
  const { name, description, prompt, message } = Object.fromEntries(new FormData(editor));
  const draft = { name, description, prompt };
  run(event.submitter, async () => {
    if (action === "preview") {
      await previewDraft(draft, message);
    } else {
      await api(action === "save" ? "drafts" : "publish", action === "save" ? "PUT" : "POST", draft);
      status.textContent = action === "save" ? "草稿已保存" : "Agent 已发布";
      await refresh();
    }
  });
});
$("pair").addEventListener("submit", (event) => {
  event.preventDefault();
  const field = event.currentTarget.elements.code;
  run(event.submitter, async () => {
    await api("connection", "POST", { code: field.value });
    field.value = "";
    await refreshConnection();
  });
});
$("unlink").addEventListener("click", (event) => run(event.currentTarget, async () => {
  await api("connection", "DELETE");
  await refreshConnection();
}));
$("toggle-connection").addEventListener("click", (event) => {
  const button = event.currentTarget;
  run(button, async () => {
    await api("connection", "PATCH", { enabled: button.dataset.enable === "true" });
    await refreshConnection();
  });
});
