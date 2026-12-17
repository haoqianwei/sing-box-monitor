(() => {
  const formatTime = new Intl.DateTimeFormat("zh-CN", {
    year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23",
  });

  function localTime(element, value) {
    const stamp = new Date(value);
    if (Number.isNaN(stamp.getTime())) {
      element.removeAttribute("datetime");
      element.textContent = value;
      return;
    }
    element.dateTime = value;
    element.textContent = formatTime.format(stamp);
  }

  document.querySelectorAll("time[datetime]").forEach((element) => {
    localTime(element, element.dateTime);
  });

  document.querySelectorAll("form[data-confirm]").forEach((form) => {
    form.addEventListener("submit", (event) => {
      if (!window.confirm(form.dataset.confirm)) event.preventDefault();
    });
  });

  for (const button of document.querySelectorAll("[data-copy]")) {
    button.addEventListener("click", async () => {
      const command = document.getElementById(button.dataset.copy);
      const feedback = document.querySelector("[data-copy-feedback]");
      if (!command || !feedback) return;
      try {
        if (!navigator.clipboard) throw new Error("Clipboard unavailable");
        await navigator.clipboard.writeText(command.textContent);
        feedback.textContent = "命令已复制";
      } catch {
        const selection = window.getSelection();
        if (selection) {
          const range = document.createRange();
          range.selectNodeContents(command);
          selection.removeAllRanges();
          selection.addRange(range);
        }
        feedback.textContent = "请手动复制选中的命令";
      }
    });
  }

  const pendingCells = Array.from(document.querySelectorAll("[data-ip-pending]"));
  if (pendingCells.length > 0) {
    let remaining = pendingCells;
    let attempts = 0;

    function renderIPInfo(cell, info) {
      if (info && info.pending && !info.location && !info.isp) {
        return false;
      }
      cell.textContent = "";
      if (info && (info.location || info.isp)) {
        if (info.location) {
          const location = document.createElement("span");
          location.className = "ip-info-value";
          location.textContent = info.location;
          cell.appendChild(location);
        }
        if (info.isp) {
          const isp = document.createElement("span");
          isp.className = info.location ? "ip-info-value muted" : "ip-info-value";
          isp.textContent = info.isp;
          cell.appendChild(isp);
        }
      } else {
        const empty = document.createElement("span");
        empty.className = "muted";
        empty.textContent = "—";
        cell.appendChild(empty);
      }
      cell.removeAttribute("data-ip-pending");
      return true;
    }

    async function refreshIPInfo() {
      if (remaining.length === 0) return;
      if (document.hidden) {
        document.addEventListener("visibilitychange", () => {
          if (!document.hidden) refreshIPInfo();
        }, {once: true});
        return;
      }
      attempts += 1;
      const ips = [...new Set(remaining.map((cell) => cell.dataset.ipPending).filter(Boolean))];
      if (ips.length === 0) return;
      const params = new URLSearchParams();
      for (const ip of ips) params.append("ip", ip);
      const controller = new AbortController();
      const timeout = window.setTimeout(() => controller.abort(), 8000);
      try {
        const response = await fetch("/admin/ip-info?" + params.toString(), {redirect: "error", signal: controller.signal});
        if (!response.ok) throw new Error("IP info unavailable");
        const data = await response.json();
        remaining = remaining.filter((cell) => !renderIPInfo(cell, data[cell.dataset.ipPending]));
      } catch {
        // Retry until attempts are exhausted, then settle remaining cells.
      } finally {
        window.clearTimeout(timeout);
      }
      if (remaining.length > 0 && attempts < 12) {
        window.setTimeout(refreshIPInfo, 1500);
      } else if (remaining.length > 0) {
        for (const cell of remaining) renderIPInfo(cell, null);
        remaining = [];
      }
    }

    window.setTimeout(refreshIPInfo, 1200);
  }

  const list = document.querySelector("[data-poll-nodes]");
  const hint = document.querySelector("[data-poll-state]");
  if (!list || !hint) return;
  let fetching = false;

  function updateNode(element, node) {
    for (const name of ["active", "dropped"]) {
      const field = element.querySelector('[data-field="' + name + '"]');
      if (field) field.textContent = node[name];
    }
    const state = element.querySelector('[data-field="state"]');
    state.textContent = node.state;
    state.dataset.tone = node.tone;
    localTime(element.querySelector('[data-field="seen"]'), node.seen);

    const dropped = element.querySelector("[data-dropped-row]");
    if (dropped) dropped.hidden = !node.dropped;
    const renew = element.querySelector('[data-action="renew"]');
    if (renew) renew.hidden = node.state !== "待安装";
    const uninstall = element.querySelector('[data-action="uninstall"]');
    if (uninstall) uninstall.hidden = node.state === "待安装";
  }

  async function poll() {
    if (document.hidden || fetching) return;
    fetching = true;
    const controller = new AbortController();
    const timeout = window.setTimeout(() => controller.abort(), 8000);
    try {
      const response = await fetch("/admin/status", {redirect: "error", signal: controller.signal});
      if (!response.ok) throw new Error("Status unavailable");
      const nodes = new Map((await response.json()).map((node) => [node.id, node]));
      const metrics = document.querySelector("[data-selected-node]");
      if (metrics) {
        const selected = metrics.dataset.selectedNode;
        const current = [...nodes.values()].filter(node => !selected || node.id === selected);
        metrics.querySelector("[data-online]").textContent = current.filter(node => node.tone === "good").length;
        metrics.querySelector("[data-active]").textContent = current.reduce((sum, node) => sum + (Number(node.active) || 0), 0);
      }
      for (const element of list.querySelectorAll("[data-node]")) {
        const node = nodes.get(element.dataset.node);
        if (node) updateNode(element, node);
        else element.remove();
      }
      if (!list.querySelector("[data-node]")) {
        list.hidden = true;
        document.querySelector("[data-node-empty]").hidden = false;
      }
      hint.textContent = "每 15 秒刷新";
    } catch {
      hint.textContent = "状态刷新失败";
    } finally {
      window.clearTimeout(timeout);
      fetching = false;
    }
  }

  window.setInterval(poll, 15000);
})();
