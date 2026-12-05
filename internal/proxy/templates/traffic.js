"use strict";

const byId = (id) => document.getElementById(id);
const number = new Intl.NumberFormat();
const decimal = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 });
const percent = new Intl.NumberFormat(undefined, { style: "percent", maximumFractionDigits: 1 });
let apiKey = "";
let pending;
let report;

function bytes(n) {
    const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"];
    let i = 0;
    while (n >= 1024 && i < units.length - 1) {
        n /= 1024;
        i++;
    }
    return decimal.format(n) + " " + units[i];
}

function utc(value) {
    return new Date(value).toISOString().slice(0, 19).replace("T", " ") + " UTC";
}

function duration(seconds) {
    const days = Math.floor(seconds / 86400);
    const hours = Math.floor(seconds % 86400 / 3600);
    const minutes = Math.floor(seconds % 3600 / 60);
    const remainder = seconds % 60;
    return [days && days + "d", hours && hours + "h", minutes && minutes + "m", remainder && remainder + "s"]
        .filter(Boolean).join(" ") || "0s";
}

function appendRow(section, name, stats) {
    const row = section.insertRow();
    const heading = document.createElement("th");
    heading.scope = "row";
    heading.textContent = name;
    row.append(heading);

    const measure = byId("measure").value;
    const values = stats[measure];
    const format = measure === "requests" ? number.format : bytes;
    const denominator = values.hit + values.miss;
    const cells = [bytes(stats.upstream_bytes), bytes(stats.downstream_bytes.total), format(values.hit),
        format(values.miss), format(values.skip), format(values.other), format(values.total),
        denominator ? percent.format(values.hit / denominator) : "—"];
    for (const [i, text] of cells.entries()) {
        const cell = row.insertCell();
        cell.textContent = text;
        if (i === 4 || i === 5) cell.hidden = !byId("details").checked;
    }
}

function renderTable() {
    byId("rows").replaceChildren();
    byId("sum").replaceChildren();
    for (const header of document.querySelectorAll("th.detail")) header.hidden = !byId("details").checked;
    if (!report || !report.totals || (report.coverage.covered_seconds === 0 && report.repositories.length === 0)) return;
    for (const repo of report.repositories) {
        const name = repo.kind === "repository" ? repo.id : repo.kind + " (group)";
        appendRow(byId("rows"), name, repo);
    }
    appendRow(byId("sum"), "All repositories", report.totals);
}

function render() {
    byId("status").textContent = "";
    if (report.coverage.status === "disabled") {
        byId("status").textContent = "Traffic collection is disabled.";
        return;
    }
    byId("report").hidden = false;
    byId("metadata").textContent = utc(report.from) + " to " + utc(report.to) + " · " +
        (report.coverage.status === "partial" ? "Partial coverage: " : "Coverage: ") + duration(report.coverage.covered_seconds);
    const storage = report.persistence;
    const persistence = [storage.mode === "disk" ? "Disk history." : "In-memory history."];
    if (storage.status === "degraded") persistence.push("Persistence degraded.");
    if (storage.last_persisted_at) persistence.push("Last saved " + utc(storage.last_persisted_at) + ".");
    byId("persistence").textContent = persistence.join(" ");
    if (report.coverage.covered_seconds === 0 && report.repositories.length === 0) {
        byId("status").textContent = "No recorded coverage in the selected window. The report updates at five-minute boundaries.";
    } else if (report.repositories.length === 0) {
        byId("status").textContent = "No repository traffic during the covered period.";
    }
    renderTable();
}

async function load() {
    if (pending) pending.abort();
    const controller = new AbortController();
    pending = controller;
    report = null;
    byId("report").hidden = true;
    renderTable();
    byId("status").textContent = "Loading report…";
    try {
        const response = await fetch("/api/cache/traffic?window=" + byId("window").value, {
            headers: apiKey ? { Authorization: "Bearer " + apiKey } : {},
            cache: "no-store", mode: "same-origin", redirect: "error", signal: controller.signal
        });
        if (controller.signal.aborted) return;
        if (response.status === 401) {
            byId("status").textContent = apiKey ? "The API key was rejected." : "This report requires an API key.";
            apiKey = "";
            byId("auth").hidden = false;
            byId("key").focus();
            return;
        }
        if (!response.ok) {
            byId("status").textContent = response.status === 429 ? "Request limit reached. Try again in a minute." :
                "Could not load the report (HTTP " + response.status + ").";
            return;
        }
        const data = await response.json();
        if (controller.signal.aborted) return;
        report = data;
        byId("auth").hidden = true;
        render();
    } catch {
        if (!controller.signal.aborted) byId("status").textContent = "Could not read the traffic report.";
    }
}

byId("auth").addEventListener("submit", (event) => {
    event.preventDefault();
    apiKey = byId("key").value;
    byId("key").value = "";
    load();
});
byId("window").addEventListener("change", load);
byId("refresh").addEventListener("click", load);
byId("measure").addEventListener("change", renderTable);
byId("details").addEventListener("change", renderTable);
load();
