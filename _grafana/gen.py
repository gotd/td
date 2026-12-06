#!/usr/bin/env python3
"""gotd Grafana dashboard: python3 _grafana/gen.py > _grafana/gotd.json

Every metric of METRICS.md has a panel (checked by
telegram/internal/metricsref). Metrics come over OTLP into Prometheus with
UTF-8 names kept (counters get _total, seconds _seconds), so queries use the
{"name", job=...} form.

Variables:
- datasource: the Prometheus data source;
- job: the job label of your service;
- group: the label that tells clients apart. gotd adds no attribute of its
  own: give each client its own MeterProvider with an instrumentation
  attribute (it becomes otel_scope_<name> with otlp.promote_scope_metadata)
  or a resource attribute, or use instance;
- client: the values of that label to show.

The downloader is usually shared by the clients, so its panels are not
split by group.
"""
import json

DS = {"type": "prometheus", "uid": "${datasource}"}
ACC = '$group=~"$client"'


def M(name, extra="", acc=True):
    parts = ['"%s"' % name, 'job=~"$job"']
    if acc:
        parts.append(ACC)
    if extra:
        parts.append(extra)
    return "{%s}" % ", ".join(parts)


panels = []
pid = 0
y = 0


def nid():
    global pid
    pid += 1
    return pid


def target(expr, legend=None, ref="A"):
    return {"datasource": DS, "expr": expr, "refId": ref, "legendFormat": legend or "__auto"}


def row(title, desc=""):
    global y
    panels.append({"type": "row", "title": title, "id": nid(), "collapsed": False, "description": desc,
                   "gridPos": {"h": 1, "w": 24, "x": 0, "y": y}, "panels": []})
    y += 1


def stat(title, desc, targets, unit, x, w=4, h=4, decimals=None, thresholds=None):
    d = {"unit": unit, "color": {"mode": "thresholds"},
         "thresholds": {"mode": "absolute", "steps": thresholds or [{"color": "green", "value": None}]}}
    if decimals is not None:
        d["decimals"] = decimals
    panels.append({"type": "stat", "title": title, "description": desc, "id": nid(), "datasource": DS,
                   "gridPos": {"h": h, "w": w, "x": x, "y": y}, "targets": targets,
                   "fieldConfig": {"defaults": d, "overrides": []},
                   "options": {"reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
                               "colorMode": "value", "graphMode": "area", "textMode": "auto",
                               "justifyMode": "auto", "orientation": "auto"}})


def ts(title, desc, targets, unit, x, w=8, h=8, stack=False, bars=False, minv=0):
    d = {"unit": unit, "custom": {"drawStyle": "bars" if bars else "line", "lineWidth": 1, "fillOpacity": 10,
                                  "stacking": {"mode": "normal" if stack else "none", "group": "A"},
                                  "showPoints": "never", "spanNulls": True}}
    if minv is not None:
        d["min"] = minv
    panels.append({"type": "timeseries", "title": title, "description": desc, "id": nid(), "datasource": DS,
                   "gridPos": {"h": h, "w": w, "x": x, "y": y}, "targets": targets,
                   "fieldConfig": {"defaults": d, "overrides": []},
                   "options": {"legend": {"displayMode": "table", "placement": "bottom",
                                          "calcs": ["lastNotNull", "max"]},
                               "tooltip": {"mode": "multi", "sort": "desc"}}})


def advance(h):
    global y
    y += h


def rate(name, by, extra="", acc=True, w="$__rate_interval"):
    return "sum by (%s) (rate(%s[%s]))" % (by, M(name, extra, acc), w)


def increase(name, by, extra="", acc=True):
    return "sum by (%s) (increase(%s[$__interval]))" % (by, M(name, extra, acc))


def q(p, name, by, extra="", acc=True):
    return "histogram_quantile(%s, sum by (%s, le) (rate(%s[$__rate_interval])))" % (p, by, M(name, extra, acc))


A = "$group"
red = lambda v: [{"color": "green", "value": None}, {"color": "red", "value": v}]
orange = lambda v, r: [{"color": "green", "value": None}, {"color": "orange", "value": v}, {"color": "red", "value": r}]

# ---------------------------------------------------------------- Overview
row("Overview")
stat("Disconnects", "Primary connections that went down (state disconnected) in the range, all DCs. gotd has "
     "no gauge of the current state; see Connection states below.",
     [target("sum by (%s) (increase(%s[$__range]))" % (A, M("gotd.client.connection.state_total", 'state="disconnected"')),
             "{{%s}}" % A)], "short", 0, thresholds=orange(1, 10))
stat("Dead connections", "Connections found dead (pings, read errors) in the range.",
     [target("sum(increase(%s[$__range]))" % M("gotd.client.connection.dead_total"), "dead")], "short", 4,
     thresholds=orange(3, 20))
stat("Auth lost", "Authorized → lost transitions (OnAuthLost) in the range. Anything but 0 needs a look.",
     [target("sum(increase(%s[$__range]))" % M("gotd.client.auth.lost_total"), "lost")], "short", 8, thresholds=red(1))
stat("RPC errors", "Share of requests that ended in an RPC error (any code), over the range.",
     [target("sum(rate(%s[$__range])) / sum(rate(%s[$__range]))" % (
         M("gotd.client.invoke.duration_seconds_count", 'result!="ok"'),
         M("gotd.client.invoke.duration_seconds_count")), "errors")], "percentunit", 12, decimals=2,
     thresholds=orange(0.02, 0.1))
stat("Invoke p95", "95th percentile of request duration, all methods.",
     [target("histogram_quantile(0.95, sum by (le) (rate(%s[$__range])))" % M("gotd.client.invoke.duration_seconds_bucket"),
             "p95")], "s", 16, thresholds=orange(1, 5))
stat("Channel gaps", "channelDifferenceTooLong gaps (OnChannelGap) in the range.",
     [target("sum(increase(%s[$__range]))" % M("gotd.updates.channel.too_long_total"), "gaps")], "short", 20,
     thresholds=orange(1, 10))
advance(4)

# ---------------------------------------------------------------- Client
row("Client: connections and requests")
ts("Connection states", "Primary connection state changes by DC: connecting, ready, disconnected.",
   [target(increase("gotd.client.connection.state_total", "%s, dc, state" % A), "{{%s}} dc{{dc}} {{state}}" % A)],
   "short", 0, bars=True)
ts("Dead connections and reconnects", "Connections found dead by kind (primary, data, cdn), reconnects of the "
   "primary connection, restarts asked by the client (timeout, migration).",
   [target(increase("gotd.client.connection.dead_total", "%s, kind" % A), "{{%s}} dead {{kind}}" % A),
    target(increase("gotd.client.connection.reconnects_total", "%s, dc" % A), "{{%s}} reconnect dc{{dc}}" % A, "B"),
    target(increase("gotd.client.connection.restarts_total", "%s, reason" % A), "{{%s}} restart {{reason}}" % A, "C")],
   "short", 8, bars=True)
ts("Migrations", "Home DC changes (*_MIGRATE) and FILE_MIGRATE hops by target DC.",
   [target(increase("gotd.client.migrations_total", "%s, dc" % A), "{{%s}} home → dc{{dc}}" % A),
    target(increase("gotd.client.file.migrations_total", "%s, dc, source" % A), "{{%s}} file → dc{{dc}} ({{source}})" % A, "B")],
   "short", 16, bars=True)
advance(8)
ts("Requests by result", "Requests per second by result: ok, rpc_error (with code), canceled, error.",
   [target(rate("gotd.client.invoke.duration_seconds_count", "%s, result, code" % A), "{{%s}} {{result}} {{code}}" % A)],
   "reqps", 0, stack=True)
ts("Request duration", "p50, p95 and p99 of request duration.",
   [target(q(0.5, "gotd.client.invoke.duration_seconds_bucket", A), "{{%s}} p50" % A),
    target(q(0.95, "gotd.client.invoke.duration_seconds_bucket", A), "{{%s}} p95" % A, "B"),
    target(q(0.99, "gotd.client.invoke.duration_seconds_bucket", A), "{{%s}} p99" % A, "C")], "s", 8)
ts("Request timeouts", "Requests that missed their RequestTimeout deadline, by method: resent or failed.",
   [target(increase("gotd.client.request.timeouts_total", "%s, method, result" % A), "{{%s}} {{method}} {{result}}" % A)],
   "short", 16, bars=True)
advance(8)
ts("Open pools", "Connection pools open now, by kind: file (other DCs), migrate, cdn, upload.",
   [target("sum by (%s, kind) (%s)" % (A, M("gotd.client.pools")), "{{%s}} {{kind}}" % A)], "short", 0)
ts("Pools created and evicted", "Pools for other DCs created (ok, error, canceled) and dropped (e.g. after "
   "AUTH_KEY_UNREGISTERED).",
   [target(increase("gotd.client.pool.created_total", "%s, dc, kind, result" % A), "{{%s}} dc{{dc}} {{kind}} {{result}}" % A),
    target(increase("gotd.client.pool.evicted_total", "%s, dc, kind, reason" % A), "{{%s}} evicted dc{{dc}} {{kind}} {{reason}}" % A, "B")],
   "short", 8, bars=True)
ts("Pool creation time", "p95 of creating a pool: connecting and transferring the authorization.",
   [target(q(0.95, "gotd.client.pool.create.duration_seconds_bucket", "%s, kind" % A), "{{%s}} {{kind}} p95" % A)], "s", 16)
advance(8)
ts("Lost authorization", "Authorized → lost transitions by reason and kind (OnAuthLost).",
   [target(increase("gotd.client.auth.lost_total", "%s, reason, kind" % A), "{{%s}} {{reason}} {{kind}}" % A)],
   "short", 0, bars=True)
ts("Restricted account", "Errors telling that the account is restricted: FROZEN_METHOD_INVALID, "
   "FROZEN_PARTICIPANT_MISSING, PHONE_NUMBER_BANNED.",
   [target(increase("gotd.client.account.restricted_total", "%s, reason" % A), "{{%s}} {{reason}}" % A)],
   "short", 8, bars=True)
advance(8)
ts("Update delays", "p95 of the server's delay (message date → server message, by kind), of the delivery above "
   "the fastest seen (network, queueing) and of processing before the handler.",
   [target(q(0.95, "gotd.client.updates.server.delay_seconds_bucket", "%s, kind" % A), "{{%s}} server {{kind}} p95" % A),
    target(q(0.95, "gotd.client.updates.receive.delay_seconds_bucket", A), "{{%s}} receive p95" % A, "B"),
    target(q(0.95, "gotd.client.updates.process.duration_seconds_bucket", A), "{{%s}} process p95" % A, "C")], "s", 0)
ts("Update handler", "p95 of the UpdateHandler call, and its errors.",
   [target(q(0.95, "gotd.client.updates.handle.duration_seconds_bucket", A), "{{%s}} p95" % A),
    target(increase("gotd.client.updates.handle.duration_seconds_count", A, 'result="error"'),
           "{{%s}} errors" % A, "B")], "s", 8)
ts("Headroom to limits", "1 - requests/ceiling of a class of requests (a method by default) at its tightest "
   "window, where the ceiling is the count that got a FLOOD_WAIT (telegram/headroom). 0 is at the ceiling, "
   "below 0 past it. The lowest by class.",
   [target("min by (%s, class) (%s)" % (A, M("gotd.client.headroom")), "{{%s}} {{class}}" % A)],
   "percentunit", 16, minv=None)
advance(8)

# ---------------------------------------------------------------- Updates
row("Updates manager")
ts("Dispatched updates", "Updates passed to the handler, live or from getDifference.",
   [target(rate("gotd.updates.dispatched_total", "%s, source" % A), "{{%s}} {{source}}" % A)], "ops", 0, stack=True)
ts("Differences", "getDifference (common) and getChannelDifference (channel) calls by result: empty, slice, full, "
   "too_long, error, inaccessible.",
   [target(increase("gotd.updates.difference.requests_total", "%s, kind, result" % A), "{{%s}} {{kind}} {{result}}" % A)],
   "short", 8, bars=True, stack=True)
ts("Difference duration", "p95 of difference calls.",
   [target(q(0.95, "gotd.updates.difference.duration_seconds_bucket", "%s, kind" % A), "{{%s}} {{kind}} p95" % A)], "s", 16)
advance(8)
ts("Why differences", "What asked for a difference: startup, pts-gap-timeout, idle-timeout, channel-too-long, …",
   [target(increase("gotd.updates.difference.triggers_total", "%s, kind, reason" % A), "{{%s}} {{kind}} {{reason}}" % A)],
   "short", 0, bars=True, stack=True)
ts("Sequence gaps", "pts, qts and seq gaps: detected, closed by waiting, closed by pending updates.",
   [target(increase("gotd.updates.gaps_total", "%s, kind, seq, action" % A), "{{%s}} {{kind}} {{seq}} {{action}}" % A)],
   "short", 8, bars=True)
ts("Updates before Run", "Batches received before the manager ran: passed, buffered, dropped, replayed.",
   [target(increase("gotd.updates.before_run_total", "%s, action" % A), "{{%s}} {{action}}" % A)], "short", 16, bars=True)
advance(8)
ts("Channel gaps", "channelDifferenceTooLong gaps by dialog (ok, stale, invalid), one per OnChannelGap call.",
   [target(increase("gotd.updates.channel.too_long_total", "%s, dialog" % A), "{{%s}} {{dialog}}" % A)],
   "short", 0, bars=True)
ts("Gap size and messages", "p95 of RemotePts − LocalPts of a gap, and of messages returned with it "
   "(gaprecovery fetches the rest).",
   [target(q(0.95, "gotd.updates.channel.gap.size_bucket", A), "{{%s}} size p95 (pts)" % A),
    target(q(0.95, "gotd.updates.channel.gap.messages_bucket", A), "{{%s}} messages p95" % A, "B")], "short", 8)
ts("Tracked channels", "Channels the manager tracks now.",
   [target("sum by (%s) (%s)" % (A, M("gotd.updates.channels.tracked")), "{{%s}}" % A)], "short", 16, minv=None)
advance(8)
ts("Channels starting to be tracked", "By source (stored state, api: TrackChannel, update, too_long) and result.",
   [target(increase("gotd.updates.channel.track_total", "%s, source, result" % A), "{{%s}} {{source}} {{result}}" % A)],
   "short", 0, bars=True)
ts("Inaccessible channels", "Channels dropped after CHANNEL_PRIVATE.",
   [target(increase("gotd.updates.channel.inaccessible_total", A), "{{%s}}" % A)], "short", 8, bars=True)
ts("Calls after stop", "Calls rejected with updates.ErrStopped, by operation; expected only around a restart.",
   [target(increase("gotd.updates.stopped_total", "%s, op" % A), "{{%s}} {{op}}" % A)], "short", 16, bars=True)
advance(8)
ts("Gap recovery", "Channel gaps read back from the history by gaprecovery, by result: complete, incomplete "
   "(limit, or the start of the gap unknown), error, dropped (queue full).",
   [target(increase("gotd.updates.gap_recovery.gaps_total", "%s, result" % A), "{{%s}} {{result}}" % A)],
   "short", 0, bars=True)
ts("Messages recovered", "Messages delivered by gaprecovery, and gaps waiting.",
   [target(increase("gotd.updates.gap_recovery.messages_total", A), "{{%s}} messages" % A),
    target("sum by (%s) (%s)" % (A, M("gotd.updates.gap_recovery.queue")), "{{%s}} queued" % A, "B")], "short", 8, bars=True)
ts("Gap recovery duration", "p50 and p95 of the time to recover a gap.",
   [target(q(0.5, "gotd.updates.gap_recovery.duration_seconds_bucket", A), "{{%s}} p50" % A),
    target(q(0.95, "gotd.updates.gap_recovery.duration_seconds_bucket", A), "{{%s}} p95" % A, "B")], "s", 16)
advance(8)
ts("Audit: missing messages", "Messages of audited channels the application still lacks Options.Confirm "
   "after they were found missing (package audit): anything above zero is an update lost without a gap "
   "report. Late: found missing, arrived within Confirm (catch-up after a restart or a gap).",
   [target(increase("gotd.updates.audit.messages_total", "%s, result" % A, extra='result="missing"'),
           "{{%s}} missing" % A),
    target(increase("gotd.updates.audit.messages_total", "%s, result" % A, extra='result="late"'),
           "{{%s}} late" % A, "B")], "short", 0, bars=True)
ts("Audit: channels", "Channels audited by result: ok, missing, error; and the messages compared.",
   [target(increase("gotd.updates.audit.channels_total", "%s, result" % A), "{{%s}} {{result}}" % A),
    target(increase("gotd.updates.audit.messages_total", "%s, result" % A), "{{%s}} {{result}} messages" % A, "B")],
   "short", 8, bars=True)
advance(8)

# ---------------------------------------------------------------- Downloader
row("Downloader", "A downloader is usually shared by the clients: not split by group.")
ts("Downloads", "Finished downloads by result: ok, error, canceled; resumed ones (WithOffset).",
   [target(increase("gotd.downloader.downloads_total", "result", acc=False), "{{result}}"),
    target(increase("gotd.downloader.resumes_total", "job", acc=False), "resumed", "B")], "short", 0, bars=True, stack=True)
ts("Part requests", "Part requests per second by kind (master, cdn, web) and result (ok, flood_wait, timeout, "
   "canceled, error).",
   [target(rate("gotd.downloader.requests_total", "kind, result", acc=False), "{{kind}} {{result}}")], "reqps", 8, stack=True)
ts("Throughput", "Bytes per second by kind.",
   [target(rate("gotd.downloader.bytes_total", "kind", acc=False), "{{kind}}")], "Bps", 16, stack=True)
advance(8)
ts("Part request duration", "p50 and p95 of a part request, by kind.",
   [target(q(0.5, "gotd.downloader.request.duration_seconds_bucket", "kind", acc=False), "{{kind}} p50"),
    target(q(0.95, "gotd.downloader.request.duration_seconds_bucket", "kind", acc=False), "{{kind}} p95", "B")], "s", 0)
ts("CDN", "Files served from a CDN DC, and upload.reuploadCdnFile requests.",
   [target(increase("gotd.downloader.cdn.redirects_total", "job", acc=False), "redirects"),
    target(increase("gotd.downloader.cdn.reuploads_total", "job", acc=False), "reuploads", "B")], "short", 8, bars=True)
ts("Hash mismatches", "Parts that failed hash verification, by kind (cdn, verify). Should stay at 0.",
   [target(increase("gotd.downloader.hash.mismatches_total", "kind", acc=False), "{{kind}}")], "short", 16, bars=True)
advance(8)
ts("File reference refreshes", "WithRefresh attempts by result: ok, not_found, error, limit.",
   [target(increase("gotd.downloader.file_reference.refreshes_total", "result", acc=False), "{{result}}")],
   "short", 0, bars=True)
ts("Verify", "Builder.Verify results against upload.getFileHashes: complete, partial, none, error.",
   [target(increase("gotd.downloader.verify_total", "result", acc=False), "{{result}}")], "short", 8, bars=True)
ts("Retries", "Retried part requests and those that ran out of retries, by operation.",
   [target(increase("gotd.downloader.retries_total", "operation", acc=False), "{{operation}} retried"),
    target(increase("gotd.downloader.retries.exhausted_total", "operation", acc=False), "{{operation}} exhausted", "B")],
   "short", 16, bars=True)
advance(8)
ts("Scheduler window", "The adaptive window per DC, requests in flight and waiting for a slot.",
   [target('sum by (dc) (%s)' % M("gotd.downloader.scheduler.window", acc=False), "window dc{{dc}}"),
    target('sum by (dc) (%s)' % M("gotd.downloader.scheduler.in_flight", acc=False), "in flight dc{{dc}}", "B"),
    target('sum by (dc) (%s)' % M("gotd.downloader.scheduler.waiting", acc=False), "waiting dc{{dc}}", "C")], "short", 0)
ts("Scheduler backoffs", "Backoffs reported to a scheduler (flood_wait, timeout) and window decreases.",
   [target(increase("gotd.downloader.scheduler.backoffs_total", "reason", acc=False), "backoff {{reason}}"),
    target(increase("gotd.downloader.scheduler.decreases_total", "dc", acc=False), "decrease dc{{dc}}", "B")],
   "short", 8, bars=True)
advance(8)

VAR_METRIC = '{"gotd.client.invoke.duration_seconds_count"}'
# --------------------------------------------------------------------- Fleet
row("Fleet", "telegram/fleet: many accounts as one. Not split by group; only the worst accounts are named.")
ts("Accounts by state", "Accounts of the fleet by state: ready, flood_wait, connecting, disconnected, idle, "
   "and the lost ones: frozen, auth_lost, banned.",
   [target("sum by (state) (%s)" % M("gotd.fleet.accounts", acc=False), "{{state}}")], "short", 0, stack=True)
ts("State changes", "Accounts moving between states. to=auth_lost, frozen or banned is accounts being lost.",
   [target(increase("gotd.fleet.transitions_total", "from, to", acc=False), "{{from}} → {{to}}")],
   "short", 8, bars=True)
ts("Outliers", "Accounts with several times the fleet's median of a signal over the window.",
   [target("sum by (signal) (%s)" % M("gotd.fleet.outliers", acc=False), "{{signal}}")], "short", 16)
advance(8)
ts("Median account", "Median over the accounts of a signal summed over the window: what a usual account does.",
   [target("max by (signal) (%s)" % M("gotd.fleet.signal.median", acc=False), "{{signal}}")], "short", 0)
ts("Worst accounts", "The accounts with the most errors, flood wait seconds and disconnects over the window.",
   [target("max by (signal, account) (%s)" % M("gotd.fleet.worst", acc=False), "{{account}} {{signal}}")],
   "short", 8, w=16)
advance(8)
ts("Groups connected", "Share of the connected accounts of each group (a proxy, an IP); 0 for a group is its proxy.",
   [target("min by (group) (%s)" % M("gotd.fleet.group.connected", acc=False), "{{group}}")],
   "percentunit", 0, w=16)
ts("Group sizes", "Accounts of each group that are not idle.",
   [target("max by (group) (%s)" % M("gotd.fleet.group.accounts", acc=False), "{{group}}")], "short", 16)
advance(8)
ts("Health checks", "Checks of running accounts by a fleet.Manager, by result.",
   [target(increase("gotd.fleet.check.duration_seconds_count", "result", acc=False), "{{result}}")],
   "short", 0, bars=True, stack=True)
ts("Health check duration", "p50 and p95 of a check: users.getUsers(self) through the account's middlewares.",
   [target(q(0.5, "gotd.fleet.check.duration_seconds_bucket", "le", acc=False).replace("sum by (le, le)", "sum by (le)"), "p50"),
    target(q(0.95, "gotd.fleet.check.duration_seconds_bucket", "le", acc=False).replace("sum by (le, le)", "sum by (le)"), "p95", "B")],
   "s", 8)
ts("Budget waits", "Connections and requests of a fleet.Manager that waited for the budget of their group "
   "(ManagerOptions.Limits) or of all accounts (Total), by group and kind.",
   [target(increase("gotd.fleet.limit.wait_seconds_count", "group, kind", acc=False), "{{group}} {{kind}}")],
   "short", 16, bars=True, stack=True)
advance(8)
ts("Budget wait time", "Seconds spent waiting for a budget per second, by group and kind: "
   "how much the budget holds the fleet back.",
   [target("sum by (group, kind) (rate(%s[$__rate_interval]))" % M("gotd.fleet.limit.wait_seconds_sum", acc=False),
           "{{group}} {{kind}}")],
   "short", 0, w=16)
ts("Headroom", "Headroom of the accounts to the server's limits by class of requests (fleet.Options.Headroom): "
   "the least and the median over the accounts that use the class. 0 is at the count that got a FLOOD_WAIT.",
   [target("min by (class) (%s)" % M("gotd.fleet.headroom", 'stat="min"', acc=False), "{{class}} min"),
    target("min by (class) (%s)" % M("gotd.fleet.headroom", 'stat="median"', acc=False), "{{class}} median", "B")],
   "percentunit", 16, minv=None)
advance(8)

dashboard = {
    "uid": "gotd",
    "title": "gotd",
    "description": "gotd metrics: connections and requests, updates, gap recovery, the downloader. "
                   "See METRICS.md in github.com/gotd/td.",
    "tags": ["gotd"],
    "timezone": "browser",
    "refresh": "1m",
    "schemaVersion": 39,
    "time": {"from": "now-6h", "to": "now"},
    "links": [{"title": "Metrics reference", "type": "link", "icon": "doc",
               "url": "https://github.com/gotd/td/blob/main/METRICS.md", "targetBlank": True}],
    "templating": {"list": [
        {"name": "datasource", "label": "Data source", "type": "datasource", "query": "prometheus",
         "current": {}, "hide": 0, "refresh": 1},
        {"name": "job", "label": "Job", "type": "query", "datasource": DS,
         "query": {"query": "label_values(%s, job)" % VAR_METRIC, "refId": "job"},
         "definition": "label_values(%s, job)" % VAR_METRIC,
         "refresh": 2, "includeAll": True, "multi": True, "allValue": ".*",
         "current": {"selected": True, "text": ["All"], "value": ["$__all"]}},
        {"name": "group", "label": "Split by", "type": "custom",
         "description": "The label that tells clients apart.",
         "query": "instance,otel_scope_account,service_name,service_instance_id",
         "current": {"selected": True, "text": "instance", "value": "instance"},
         "options": [], "multi": False, "includeAll": False},
        {"name": "client", "label": "Client", "type": "query", "datasource": DS,
         "query": {"query": 'label_values({"gotd.client.invoke.duration_seconds_count", job=~"$job"}, $group)',
                   "refId": "client"},
         "definition": 'label_values({"gotd.client.invoke.duration_seconds_count", job=~"$job"}, $group)',
         "refresh": 2, "includeAll": True, "multi": True, "allValue": ".*",
         "current": {"selected": True, "text": ["All"], "value": ["$__all"]}},
    ]},
    "annotations": {"list": []},
    "panels": panels,
}
print(json.dumps(dashboard, indent=1, ensure_ascii=False))
