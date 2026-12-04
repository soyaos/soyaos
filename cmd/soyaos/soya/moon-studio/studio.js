const $ = (id) => document.getElementById(id);
const editor = $("editor");
const status = $("status");
let key = sessionStorage.getItem("soya-moon-admin") || "";
let drafts = [];

async function api(path, method = "GET", body) {
  const response = await fetch("/moon/api/" + path, {
    method,
    headers: { Authorization: "Bearer " + key, "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (response.status === 204) return;
  const data = await response.json();
  if (!response.ok) throw new Error(data.error || "Moon 请求失败");
  return data;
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
  $("planet-status").textContent = link.id ? (link.online ? "Cloud 已连接" : "已配对，等待 Cloud 连接") : "仅本地访问";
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
  sessionStorage.setItem("soya-moon-admin", key);
  $("unlock").hidden = true;
  $("workspace").hidden = false;
}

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
      const result = await api("preview", "POST", { draft, message });
      $("response").textContent = result.content;
      $("response").hidden = false;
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
