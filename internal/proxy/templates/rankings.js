"use strict";

const element = id => document.getElementById(id);
const number = new Intl.NumberFormat();
let pending;

function clearReport() {
    if (pending) pending.abort();
    pending = undefined;
    element("report").hidden = true;
    element("rows").replaceChildren();
    element("status").textContent = "";
}

class CounterPrecisionError extends Error {}

function parseReport(text) {
    return JSON.parse(text, (_key, value, context) => {
        if (typeof value !== "number" || Number.isSafeInteger(value)) return value;
        // The API returns uint64 counters. A reviver with source access can
        // recover the original decimal digits after JSON converted them to Number.
        if (context && typeof context.source === "string" && typeof BigInt === "function") {
            return BigInt(context.source);
        }
        throw new CounterPrecisionError();
    });
}

function formatBounds(bounds) {
    if (bounds.lower === bounds.upper) return number.format(bounds.lower);
    return number.format(bounds.lower) + "–" + number.format(bounds.upper);
}

function render(report) {
    if (report.status === "disabled") {
        element("status").textContent = "Collection is disabled for this ranking.";
        return;
    }
    const packages = report.kind === "packages";
    element("title").textContent = packages ? "Popular cached packages" : "Active clients";
    element("identity").textContent = packages ? "Repository / package" : "Client ID";
    const missing = (Date.parse(report.to) - Date.parse(report.from)) / 1000 - report.coverage.covered_seconds;
    element("coverage").textContent = report.from + " to " + report.to + " (UTC) · " +
        number.format(report.coverage.covered_seconds) + " s observed · " + number.format(missing) +
        " s missing · Storage: " + report.persistence + " · Unattributed requests: " + number.format(report.unattributed);
    const unit = report.metric === "bytes" ? " bytes" : " requests";
    const precision = report.approximate
        ? "Ordered by lower bound. The per-entry error is at most " + number.format(report.error_bound) + unit + "."
        : "Exact order for the observed period.";
    const outside = report.omitted_upper_bound;
    element("precision").textContent = outside > 0
        ? precision + " Each entry outside this list has at most " + number.format(outside) + unit + "."
        : precision;
    for (const row of report.rows) {
        const tr = element("rows").insertRow();
        const heading = document.createElement("th");
        heading.scope = "row";
        heading.textContent = row.key;
        tr.append(heading);
        tr.insertCell().textContent = formatBounds(row.requests);
        tr.insertCell().textContent = formatBounds(row.bytes);
    }
    if (!report.rows.length) {
        element("status").textContent = report.approximate
            ? "Activity was observed, but no candidate retained a positive lower bound."
            : "No ranked entries for this measure in the completed hours.";
    }
    element("report").hidden = false;
}

element("controls").addEventListener("input", clearReport);
element("controls").addEventListener("submit", async event => {
    event.preventDefault();
    clearReport();
    const request = new AbortController();
    pending = request;
    const query = new URLSearchParams();
    for (const id of ["kind", "sort", "window", "limit"]) query.set(id, element(id).value);
    element("status").textContent = "Loading…";
    try {
        const response = await fetch("/api/cache/rankings?" + query, {
            headers: { Authorization: "Bearer " + element("key").value },
            cache: "no-store", redirect: "error", signal: request.signal
        });
        if (pending !== request) return;
        if (!response.ok) {
            const messages = { 401: "A valid management API key is required.", 429: "Report busy or rate limited. Try again shortly.", 503: "Management API authentication is disabled." };
            element("status").textContent = messages[response.status] || "Request failed (HTTP " + response.status + ").";
            if (response.status === 401) element("key").value = "";
            return;
        }
        const report = parseReport(await response.text());
        if (pending !== request) return;
        element("status").textContent = "";
        render(report);
    } catch (error) {
        if (pending !== request) return;
        element("status").textContent = error instanceof CounterPrecisionError
            ? "This browser cannot display these counters exactly. Use a newer browser or read the API response."
            : "Could not load the ranking.";
    }
});

window.addEventListener("pagehide", () => {
    clearReport();
    element("key").value = "";
});
