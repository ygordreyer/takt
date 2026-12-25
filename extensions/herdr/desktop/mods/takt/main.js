// The selected space is the only machine selector. Never retry a remote
// command on the client or move a pending confirmation to a different host.
import { View, div, svg, image, PathBuilder } from "gpui-kit";
import { h_flex, v_flex, InputState, Input, Switch } from "gpui-base";
import { layout, layouts, shared, appHome, readTextFile, closeOverlay, panes, run, checking, exec, props as currentProps, spaces, theme, window } from "herdr";

const views = ["fleet", "accounts"];
// takt wake returns once the worker is back: an overflow worker's own wake
// command may take 2 minutes, then the coordinator waits up to 3 more.
const wakeTimeout = 330000;
const providers = ["claude", "codex", "pi", "opencode", "copilot", "grok", "agy", "cursor", "amp"];
const target = () => spaces().find(space => space.active)?.machine;
const hostName = host => host === null ? "This computer" : host;
// 12345.6 → "12,345", the same on every host.
const thousands = n => String(Math.floor(n)).replace(/\B(?=(\d{3})+$)/g, ",");
const label = text => div().min_w(0).truncate().child(text);
const button = (id, text, click, t) => h_flex().id(id).flex_none().items_center()
  .justify_center().rounded(6).px(8).h(25).text_size(12).font_medium().cursor_pointer()
  .hover(s => s.bg(t.hover).text_color(t.foreground)).on_click((_, cx) => click(cx)).child(text);

function palette() {
  const t = theme();
  // Use native theme colors for text and states, with contrasting provider
  // tints on both light and dark surfaces.
  const rgb = (t.surface ?? t.background).slice(1, 7).match(/../g).map(x => parseInt(x, 16));
  const dark = rgb[0] * .299 + rgb[1] * .587 + rgb[2] * .114 < 135;
  const colors = dark
    ? ["#f69a71", "#87acf9", t.foreground, "#bca4fe", t.foreground, t.foreground, "#62ccab"]
    : ["#bd5128", "#3064ca", t.foreground, "#7249cc", t.foreground, t.foreground, "#037c61"];
  return { ...t, dark, green: dark ? "#73d6a4" : "#097347", amber: dark ? "#ffb360" : "#ab5205",
    tint: id => colors[providers.indexOf(id)] ?? t.accent };
}

function meter(m, tint, slim, t) {
  const pct = Math.max(0, Math.min(100, m.used));
  const tone = pct >= 90 ? t.amber : tint;
  return h_flex().h(20).gap(7).items_center().text_color(t.muted).text_size(11.5)
    .tooltip([m.name + " · " + pct.toFixed(1) + "% used", m.tooltip].filter(Boolean).join(" · "))
    .child(label(m.name).w(slim ? 48 : 65))
    .child(div().flex_1().min_w(12).relative().h(5).rounded(3).bg(t.border)
      .child(div().h(5).rounded(3).w(pct + "%").bg(tone))
      .children((m.markers || []).map(mark => div().absolute().top(-4)
        .left(Math.min(98, Math.max(0, mark.used)) + "%").w(3).h(13).rounded(2).bg(t.foreground))))
    .child(div().w(34).text_right().text_color(pct >= 90 ? tone : t.foreground)
      .child(Math.round(pct) + "%"))
    .child(label(m.hint || "").text_right().w(slim ? 46 : 62));
}

// Keep job colors consistent across themes and between cards and allocation bars.
const priorityColor = (p, t) => ({ P0: "#ff6938", P1: "#63aafa", P2: "#31c9bd", P3: "#939aa8" })[p] || t.muted;
const memory = n => n >= 1024 ? (n/1024).toFixed(n%1024 ? 1 : 0) + "G" : n + "M";

const mono = text => label(text).font_family("JetBrains Mono").text_size(11);
function logSummary(log, matches, filter) {
  const events = matches.filter(r => r.kind === "event").length;
  const jobs = log.filter(r => r.kind === "recent").length;
  const state = filter === "all" ? "recent" : filter;
  const count = (matches.length-events) + " " + state + " of the last " + jobs + (jobs === 1 ? " job" : " jobs");
  return count + (events ? " · " + events + (events === 1 ? " event" : " events") : "");
}

function jobInfo(j) {
  return [j.title, [j.priority, ...(j.tags || [])].filter(Boolean).join(" · "), j.warning,
    ...(j.facts || []), j.kind === "recent" && [j.machine, new Date(j.at).toTimeString().slice(0,8),
      j.exit_code && "exit " + j.exit_code].filter(Boolean).join(" · ")].filter(Boolean);
}

// Match dashboard.html jobDetails. Only the panel API's explicit job
// fields are available here. Format timestamps in the viewer's time zone.
function jobFields(j) {
  const d = j.job;
  const fields = [];
  const add = (name, value) => { if (value) fields.push([name,value]); };
  if (!d) {
    // Older Takt hosts only send unlabelled facts.
    add("Waits", j.warning);
    for (const fact of j.facts || []) add("",fact);
    return fields;
  }
  if (d.has_command) add("Command","Available on the host");
  if (d.shares) add("Shares","job "+d.shares);
  else if (j.kind === "queue") {
    add("Waits",(j.warning || "waiting").split(" · ").join("\n"));
    if (d.requeues) add("Requeued",d.requeues + (d.requeues === 1 ? " time" : " times"));
  }
  const who = (d.requested_by || "").replace(/\s*\(([^()]*)\)$/,", session $1");
  add("Asked by",[who,d.submitter && "from "+d.submitter].filter(Boolean).join(", "));
  add("Project",d.project);
  add("Features",d.features?.join(", ") || "none");
  add("Machine",j.machine ? j.machine+(d.vm ? " ("+d.vm+")" : "") : d.pin && "only "+d.pin);
  if (d.step) add("Step","building its "+d.step+" (its timeout starts after)");
  const live = j.measured_cpu || j.measured_mem || d.gpu;
  if (!d.shares) {
    const asked = d.asked_cores && d.asked_cores !== d.cores ? " (asked "+d.asked_cores+" cores)" : "";
    add(live ? "Asked" : "Reserved",d.cores+(d.cores === 1 ? " core " : " cores ")+memory(d.memory)+asked);
    if (live) {
      add("Uses",[j.measured_cpu && (Math.round((j.cpu || 0)*10)/10).toFixed(1)+" cores",
        j.measured_mem && memory(j.memory || 0), d.gpu && memory(d.gpu)+" GPU memory"].filter(Boolean).join(" · ")+" now");
    } else {
      const used = [d.peak_mem_mb && "peak "+memory(d.peak_mem_mb),
        d.peak_gpu_mem_mb && "peak "+memory(d.peak_gpu_mem_mb)+" GPU memory",
        d.avg_cpu_cores && d.avg_cpu_cores.toFixed(1)+" cores on average"].filter(Boolean).join(" · ");
      add("Used",used || (j.kind === "job" && "measured when it ends"));
    }
  }
  const at = (name,ms) => ms && name+" "+new Date(ms).toTimeString().slice(0,8);
  add("Times",[at("queued",d.created),at("started",d.started),at("ended",d.ended)].filter(Boolean).join(" · "));
  if (j.kind === "recent") add("Exit",j.badge+" · exit "+(j.exit_code || 0));
  add("Sizing",d.sizing);
  add("Memory",d.clamp);
  add("Job",j.id);
  return fields;
}

function expandedJob(j, width, t) {
  const line = h_flex().flex_wrap().items_center().gap(6)
    .child(mono(j.priority).px(5).py(2).rounded(4).bg(priorityColor(j.priority,t)).text_color("#14171c"))
    .child(div().min_w(0).font_semibold().child(j.title));
  if (j.who) line.child(div().text_size(12).text_color(t.muted).child(j.who));
  for (const tag of j.tags || []) line.child(div().text_size(10).text_color(t.muted)
    .border_1().border_color(t.border).rounded(4).px(5).py(2).child(tag));
  const meta = h_flex().flex_wrap().items_center().gap(10).text_color(t.muted).text_size(11);
  if (j.kind === "recent") meta.child(label(j.badge).text_color(j.badge === "done" ? t.green : t.amber));
  if (j.wait_short || j.warning) meta.child(div().child(j.wait_short || j.warning));
  if (!j.job?.shares && (j.memory || j.measured_mem)) meta.child(mono(+(j.cpu || 0).toFixed(1)
    +(j.cpu === 1 ? " core " : " cores ")+memory(j.memory || 0)));
  if (j.hint) meta.child(mono(j.hint.replace(/^wait /,"")));
  if (j.kind === "recent" && j.at) meta.child(mono([j.machine,new Date(j.at).toTimeString().slice(0,8)].filter(Boolean).join(" · ")));
  const stacked = width <= 640;
  const heading = stacked ? v_flex().gap(8) : h_flex().items_center().gap(10);
  if (!stacked) line.flex_1().min_w(0);
  const details = v_flex().gap(stacked ? 5 : 3).px(10).py(8).rounded(6).bg(t.raised)
    .font_family("JetBrains Mono").text_size(11);
  for (const [name,value] of jobFields(j)) {
    const pair = stacked ? v_flex().gap(1) : h_flex().gap(12).items_start();
    if (name) pair.child(div().w(60).flex_none().text_color(t.muted).child(name));
    pair.child(div().min_w(0).when(!stacked, el => el.flex_1()).child(value));
    details.child(pair);
  }
  return v_flex().relative().flex_none().gap(8).px(10).py(6).rounded(6)
    .bg(t.dark ? "#ffffff0b" : "#0000000a").child(heading.child(line).child(meta)).child(details)
    .child(div().absolute().left(0).top(0).w(3).h(32).rounded(2).bg(priorityColor(j.priority,t)));
}

function queueLabel(j) {
  return (j.wait_short || j.warning || "").replace(/^(waits for|waiting for) (the )?/i,"")
    .replace(/^room on a machine with .+$/i,"capacity")
    .replace(/ on a machine with .+$/i,"");
}

function reasonWidth(width) {
  return Math.min(155,width*.32);
}

function liveState(panel, t) {
  if (panel.demo || panel.data?.demo) return [t.amber,"Demo"];
  if (panel.problem) return [t.amber,"Refresh failed"];
  if (!panel.data) return [t.muted,panel.host === undefined ? "No host selected" : "Connecting"];
  return [t.green,panel.view === "accounts" ? "Live · checks accounts every 2 seconds" : "Live · checks Fleet every 2 seconds"];
}

// Use the row's available width. A wide dashboard can still have a narrow queue.
function jobColumns(j, width) {
  // Leave room for the title and elapsed time. Shrink long titles on
  // wider rows so one verbose job cannot hide all its resource readings.
  const title = Math.min(196, Math.max(50, j.title.length * 7));
  let room = width - title - (j.hint ? 90 : 30) - (j.kind === "recent" ? 64 : 0);
  const size = j.kind !== "queue" && !j.warning && room >= 120;
  if (size) room -= 120;
  else if (j.warning || j.kind === "queue") room -= Math.min(200,width*.35);
  return {size, owner: room >= 82 ? Math.min(140,room-10) : 0};
}

function jobCard(j, width, t) {
  const columns = jobColumns(j, width);
  const recent = j.kind === "recent";
  const line = h_flex().flex_1().min_w(0).items_center().h(32).gap(10).px(10)
    .rounded(6).bg(t.dark ? "#ffffff0b" : "#0000000a").hover(s => s.bg(t.hover)).tooltip(jobInfo(j).join("\n"))
    .child(label(j.title).flex_1().font_medium());
  if (columns.owner) line.child(label(j.who || "").w(columns.owner).text_size(12).text_color(t.muted));
  if (recent) line.child(label(j.badge).text_size(11).text_color(j.badge === "done" ? t.green : t.amber));
  if (j.kind === "queue") {
    const why = queueLabel(j);
    line.child(label(why).w(reasonWidth(width)).flex_none().text_size(11).text_color(t.muted));
  } else if (j.warning) line.child(label(width >= 560 ? j.warning : "!").max_w(160).text_color(t.amber));
  else if (columns.size) {
    line.child(mono(j.memory ? +(j.cpu || 0).toFixed(1) + (j.cpu === 1 ? " core" : " cores") : "shared").w(65).text_right().text_color(t.muted))
      .child(mono(j.memory ? memory(j.memory) : "").w(40).text_right().text_color(t.muted));
  }
  if (j.hint) line.child(mono(j.hint.replace(/^wait /,"")).flex_none().w(51).text_right().text_color(t.muted));
  return div().relative().flex_none().rounded(6).overflow_hidden()
    .child(line)
    .child(div().absolute().left(0).top(0).w(3).h(32).rounded(2).bg(priorityColor(j.priority,t)));
}

// Same fitting rule as dashboard.html allocParts. A measured job takes its
// actual share first. Reservations divide the remaining room proportionally.
function shares(key, total, jobs, h) {
  const ram = key === "memory";
  const measured = j => ram ? j.measured_mem : j.measured_cpu;
  const live = jobs.length ? jobs.some(measured) : !!(ram ? h.mem_live : h.cpu_live);
  let used = 0, reserved = 0;
  for (const j of jobs) {
    if (measured(j)) used += j[key] || 0;
    else reserved += j[key] || 0;
  }
  const fit = live && reserved && total ? Math.min(1, Math.max(0,total-used) / reserved) : 1;
  const sum = used + reserved * fit, scale = Math.max(1,total,sum);
  const budget = ram && live && h.mem_live ? h.budget || 0 : 0;
  let keep = ram ? h.reserved_mem || 0 : h.reserved_cpu || 0;
  if (budget) keep = Math.max(0,total-budget);
  if (!ram && live) keep += Math.max(0,(h.busy || 0)*total/100 - sum);
  const widths = jobs.map(j => (j[key] || 0) * (measured(j) ? 1 : fit) / scale * 100);
  return {live, sum, budget, widths, keep: (live ? Math.min(keep, Math.max(0, scale-sum)) : keep) / scale * 100};
}

function hatching(keep, width, t) {
  const hatch = h_flex().flex_none().overflow_hidden().w(keep+"%").gap(3).tooltip("Reserved capacity");
  for (let n=0; n<Math.ceil(width*keep/500); n++) hatch.child(div().flex_none().w(2).h(10).bg(t.muted).opacity(.45));
  return hatch;
}

function allocation(key, total, jobs, h, width, t) {
  const ram = key === "memory";
  const {live, sum, budget, widths, keep} = shares(key,total,jobs,h);
  const track = h_flex().flex_1().min_w(0).h(10).rounded(4).overflow_hidden().bg(t.border);
  widths.forEach((value,i) => {
    if (value > 0) track.child(div().flex_none().h(10).w(value+"%").bg(priorityColor(jobs[i].priority,t))
      .border_r(1).border_color(t.surface).tooltip(jobs[i].title + " · " + jobs[i].detail));
  });
  if (keep > 0) {
    track.child(div().flex_1());
    track.child(hatching(keep,width,t));
  }
  const fmt = ram ? memory : n => String(+n.toFixed(1));
  const units = ram ? "" : " cores";
  let caption = fmt(sum) + " of " + fmt(budget || total) + units;
  if (live) {
    caption = "jobs use " + fmt(sum) + (budget ? " of their " : " of ") + fmt(budget || total) + units;
    if (!ram && h.cpu_live && h.busy >= 85) caption += " · pressure " + Math.round(h.cpu_pressure || 0) + "%";
  }
  else caption += " reserved" + (ram ? " · " + memory(h.free || 0) + " free" : " · " + Math.round(h.busy || 0) + "% busy");
  const title = ram ? "Memory" : "CPU";
  const text = label(caption).text_color(t.muted).tooltip(caption);
  const row = h_flex().items_center().gap(7).text_size(11)
    .child(div().w(57).text_size(12).child(title)).child(track);
  if (width <= 640) return v_flex().gap(2).child(row).child(text.ml(64).text_size(11));
  return row.child(text);
}

function vramBar(card, index, count, width, t) {
  const total = card.total_mb, held = card.held_mb || 0;
  const free = Math.max(0,total - card.used_mb - held);
  const title = card.number ? "VRAM " + card.number : count > 1 ? "VRAM " + (index+1) : "VRAM";
  const caption = memory(card.used_mb) + " of " + memory(total) +
    " used" + (card.usage_only ? "" : " · " + memory(free) + " available");
  const track = h_flex().flex_1().min_w(0).h(10).rounded(4).overflow_hidden().bg(t.border)
    .child(div().h(10).w(Math.min(100,100*card.used_mb/total)+"%").bg("#31c9bd"))
    .child(div().flex_1());
  if (held) track.child(hatching(100*held/total,width,t));
  const row = h_flex().items_center().gap(7).text_size(12)
    .tooltip([card.name,caption,held && memory(held)+" kept free or held for loading jobs"].filter(Boolean).join(" · "))
    .child(div().w(57).child(title)).child(track);
  const text = mono(caption).text_color(t.muted);
  return width <= 640 ? v_flex().gap(2).child(row).child(text.ml(64)) : row.child(text);
}

function spark(stat, t, compact, detailed = false) {
  const io = stat.name === "DSK" || stat.name === "NET";
  const width = detailed ? (compact ? 21 : io || stat.name === "GPU" ? 36 : 42) : (compact ? 17 : 33);
  const h = detailed ? 22 : 15;
  const bar = detailed ? 2 : 1;
  const samples = (stat.samples || []).slice(-Math.floor((width+1)/(bar+1)));
  if (!samples.length) return div().h(1).w(width).bg(t.border);
  // Clip: at a fractional display scale each 1px bar and gap can round up, and
  // a row wider than its box would grow leftwards over the label.
  const chart = h_flex().w(width).justify_end().items_end().gap(1).flex_none().h(h).overflow_hidden();
  if (detailed && io) {
    // Match the web strip: reads and uploads above, writes and downloads below.
    const floor = stat.name === "DSK" ? 524288 : 10240;
    const peak = Math.max(floor,...samples.flat())*1.08;
    const height = n => n ? Math.max(1,Math.round(10*n/peak)) : 0;
    for (const [a,b] of samples) {
      const net = stat.name === "NET";
      chart.child(v_flex().w(bar).flex_none()
        .child(v_flex().h(11).justify_end().child(div().h(height(net ? b : a)).bg(net ? "#66a8f3" : "#31c9bd")))
        .child(v_flex().h(11).child(div().h(height(net ? a : b)).bg("#ff743e"))));
    }
    return chart;
  }
  const scale = io ? Math.max(1,...samples.map(([a,b]) => a+b)) : 100;
  const height = n => Math.max(0, Math.min(h, Math.round(h*n/scale)));
  for (const [a,b] of samples) {
    chart.child(v_flex().w(bar).flex_none()
      .child(div().h(Math.min(height(b), h-height(a))).bg(detailed ? "#66a8f3" : "#ff743e"))
      .child(div().h(height(a)).bg(stat.name === "GPU" ? "#31c9bd" : detailed ? "#ff743e" : "#66a8f3")));
  }
  return chart;
}

function statSpace(width, name) {
  return width - 58 - Math.min(name.length * 8, width * .32);
}

function summaryStats(stats, room) {
  const selected = [];
  // Match the reading slots in dashboard.html. Disk and network values
  // are longer than percentages even on hosts without GPU telemetry.
  const limit = {CPU:0,MEM:170,GPU:250,DSK:450,NET:600};
  if (!stats.some(s => s.name === "GPU")) { limit.DSK -= 100; limit.NET -= 100; }
  if (!stats.some(s => s.name === "DSK")) limit.NET -= 145;
  for (const name of ["CPU","MEM","GPU","DSK","NET"]) {
    const choices = stats.filter(s => s.name === name);
    if (!choices.length) continue;
    if (room < limit[name]) break;
    selected.push(choices.reduce((a,b) => parseFloat(b.value) > parseFloat(a.value) ? b : a));
  }
  return selected;
}

// Keep the full set of histories above the bars, including devices
// that do not fit in the machine heading. Each row has fixed columns.
function historyStrip(stats, width, t) {
  const columns = Math.max(1,Math.min(stats.length,width <= 640 ? 2 : 5,Math.floor((width-12)/151)));
  const strip = v_flex().flex_none().gap(8).py(7).px(9).border_1().border_color(t.border).rounded(8);
  for (let i=0; i<stats.length; i+=columns) {
    const row = h_flex().gap(10);
    for (let k=0; k<columns; k++) {
      const stat = stats[i+k];
      if (!stat) { row.child(div().flex_1()); continue; }
      const text = [stat.name,stat.value,stat.hint].filter(Boolean).join(" · ");
      const compact = (width-20)/columns < 175;
      row.child(h_flex().flex_1().min_w(0).gap(5).items_center().tooltip(text)
        .child(v_flex().text_size(8).text_color(t.muted).children([...stat.name].map(c => div().h(9).child(c))))
        .child(spark(stat,t,compact,true))
        .child(v_flex().flex_1().min_w(0)
          .child(mono(stat.value).text_size(10).font_semibold())
          .child(mono(stat.hint || "").text_size(10).text_color(t.muted))));
    }
    strip.child(row);
  }
  return strip;
}

function ring(percent, size, t) {
  const box = div().relative().flex_none().size(size);
  const c = size / 2, stroke = size > 24 ? 5 : 2, radius = c - stroke / 2;
  for (const [value, color] of [[100,t.border],[percent,percent >= 80 ? t.amber : "#66a8f3"]]) {
    if (!(value > 0)) continue;
    const angle = 2 * Math.PI * Math.min(value,99.99) / 100;
    const path = PathBuilder.stroke(stroke).move_to(c,c-radius)
      .arc_to(radius,radius,0,value>50,true,c+radius*Math.sin(angle),c-radius*Math.cos(angle)).build();
    box.child(globalThis.window.paint_path(path,color).absolute().inset_0());
  }
  if (size > 24) box.child(h_flex().absolute().inset_0().items_center().justify_center()
    .child(label(Math.round(percent)+"%").font_semibold().text_size(12)));
  return box;
}

function drawer(cards, width, t) {
  const body = v_flex().flex_none().gap(8).rounded(10).border_1().border_color(t.border).p(10).text_size(12);
  const cols = width <= 640 ? 1 : Math.max(1,Math.floor((width-16)/270));
  for (let i=0; i<cards.length; i+=cols) {
    const row = h_flex().items_start().gap(10);
    for (const card of cards.slice(i,i+cols)) {
      const cell = v_flex().flex_1().min_w(0).gap(8).p(10).border_1().border_color(t.border).bg(t.surface).rounded(8)
        .child(h_flex().items_center().gap(7).child(label(card.title.toUpperCase()).text_size(10).font_semibold())
          .child(label(card.hint || "").flex_1().text_right().text_color(t.muted).tooltip(card.hint || "")));
      if (card.cores?.length) cell.child(h_flex().flex_wrap().gap(4).children(card.cores.map((v,k) =>
        ring(v,16,t).tooltip("Core "+k+" · "+Math.round(v)+"%"))));
      if (card.rings?.length) cell.child(h_flex().flex_wrap().justify_around().gap(5).children(card.rings.map(r =>
        v_flex().gap(3).items_center().child(ring(r.used,56,t)).child(label(r.name).text_size(11))
          .child(label(r.hint || "").text_size(10).text_color(t.muted)))));
      for (const line of card.lines || []) cell.child(div().child(line));
      row.child(cell);
    }
    body.child(row);
  }
  return body;
}

// Older hosts send the update reason and command in a single readiness line.
function machineNotes(host, open) {
  const notes = [];
  for (const item of host?.readiness || []) {
    if (host.needs?.includes(item)) continue;
    if (item.startsWith("update to ")) {
      if (host.upgrade) continue;
      if (!open) {
        notes.push("Couldn’t " + item.split(" · ")[0]);
        continue;
      }
    }
    notes.push(item);
  }
  return notes;
}

function lane(panel, machine, jobs, width, t) {
  const block = v_flex().id("lane-"+machine.title).gap(4).flex_none().py(9).border_b(1).border_color(t.border);
  const h = machine.host;
  const open = panel.drawers.has(machine.title);
  const draining = machine.badge === "draining";
  const dot = draining || h?.paused ? (t.dark ? "#86aee0" : "#3b6ea8") : machine.highlight ? t.green : h?.readiness?.length ? t.amber : t.muted;
  const header = h_flex().items_center().gap(6).h(28)
    .on_hover((over,cx) => { panel.hovered = over ? machine.title : null; cx.notify(); });
  const title = h_flex().flex_1().min_w(0).items_center().gap(6).id("stats-"+machine.title).cursor_pointer()
    .tooltip([machine.title, h?.os, h?.coordinator && "Coordinator", h?.overflow && "Overflow worker", open ? "Hide details" : "Show details"].filter(Boolean).join(" · "))
    .on_click((_,cx) => {
      if (open) panel.drawers.delete(machine.title);
      else panel.drawers.add(machine.title);
      cx.notify();
    })
    .child(div().flex_none().size(8).rounded(4).bg(dot))
    .child(label(machine.title).flex_1().font_semibold().text_size(14));
  if (open && h?.online) {
    title.child(label([h.os,h.coordinator && "Coordinator", draining && "draining"].filter(Boolean).join(" · ")).text_size(12).text_color(t.muted));
  } else if (!open && machine.highlight && machine.stats?.length) {
    const room = statSpace(width, machine.title);
    const stats = summaryStats(machine.stats, room);
    const compact = room < 306 && (room < 204 || stats.length > 2);
    const readings = h_flex().flex_none().items_center().gap(12);
    for (const stat of stats) {
      const value = stat.value.split(" · ")[0];
      readings.child(h_flex().flex_none().gap(4).items_center().tooltip([stat.name,stat.value,stat.hint].filter(Boolean).join(" · "))
        .child(mono(stat.name).flex_none().text_color(t.muted))
        .when(room >= 86, el => el.child(spark(stat,t,compact))).child(mono(value).flex_none().w(stat.name === "NET" ? 84 : stat.name === "DSK" ? 74 : 28)));
    }
    title.child(readings);
  } else {
    title.child(label(machine.highlight ? jobs.length ? "Running" : "Idle" : machine.badge).text_size(12).text_color(h?.readiness?.length ? t.amber : t.muted));
  }
  header.child(title);
  if (h?.can_wake && !panel.demo && (open || panel.hovered === machine.title))
    header.child(button("wake-"+machine.title, "Wake", cx => panel.machineAction(machine, "Wake", ["wake", machine.title], cx), t));
  if (h) header.child(button("settings-"+machine.title, "•••", cx => {
    panel.openMenu(machine); cx.notify();
  }, t).text_color(t.muted).tooltip("Machine settings"));
  block.child(header);
  if (panel.menu === machine.title && h) block.child(panel.settings(machine, t));
  if (h?.upgrade) block.child(label(h.upgrade).text_color(t.muted).text_size(12));
  for (const item of machineNotes(h, open)) block.child(div().text_color(t.amber).text_size(12).child(item));
  if (open && h) {
    const info = [h.os, h.coordinator && "Coordinator", machine.at && "Asleep since "+new Date(machine.at).toTimeString().slice(0,5),
      h.auto_sleep && "Auto-sleep", h.interactive && "Interactive"].filter(Boolean);
    if (!h.online && info.length) block.child(div().text_color(t.muted).text_size(12).child(info.join(" · ")));
    if (h.online) {
      if (machine.stats?.length) block.child(historyStrip(machine.stats,width,t)
        .id("history-"+machine.title).cursor_pointer().on_click((_,cx) => {
          panel.drawers.delete(machine.title);
          cx.notify();
        }));
      if (machine.cores) block.child(allocation("cpu",machine.cores,jobs,h,width,t));
      if (machine.total_mb) block.child(allocation("memory",machine.total_mb,jobs,h,width,t));
      const cards = (h.vram || []).filter(v => !v.reserved);
      for (const [i,v] of cards.entries()) block.child(vramBar(v,i,cards.length,width,t));
      if (h.metrics?.length) {
        const show = panel.hardware.has(machine.title);
        block.child(h_flex().child(button("hardware-"+machine.title, (show ? "▾ " : "▸ ")+"Hardware details", cx => {
          if (show) panel.hardware.delete(machine.title);
          else panel.hardware.add(machine.title);
          cx.notify();
        }, t).text_color(t.muted)));
        if (show) block.child(drawer(h.metrics,width,t));
      }
    }
  }
  for (const j of jobs) block.child(panel.job(j,t,width));
  for (const text of h?.pressure || []) block.child(div().text_color(t.amber).child(text));
  return block;
}

// The palette can open an overlay even without a visible Takt pane.
function sidebarPlan(tree) {
  const nodes = [];
  function visit(n) {
    nodes.push(n);
    for (const child of n.children || []) visit(child);
  }
  visit(tree);
  const dock = nodes.find(n => n.id === "takt");
  if (dock && dock.content?.mod !== "takt") throw Error("Another block uses the ID takt.");
  if (!dock && nodes.some(n => n.content?.mod === "takt")) throw Error("This layout already has a custom Takt block.");
  const workspace = nodes.find(n => n.content?.tab === "active");
  const row = tree.type === "row" ? tree : nodes.find(n => n.type === "row" && n.children.includes(workspace));
  if (dock) {
    const parent = nodes.find(n => n.children?.includes(dock));
    if (!parent || parent.children.length < 2) throw Error("This layout needs a workspace beside Takt.");
    parent.children.splice(parent.children.indexOf(dock),1);
    if (parent.id === "takt-row" && parent.children.length === 1 && tree.children?.includes(parent))
      tree.children[tree.children.indexOf(parent)] = parent.children[0];
  } else {
    const block = {id:"takt",type:"block",size:{px:354},min:260,max:800,resizable:true,content:{mod:"takt"}};
    if (row) row.children.push(block);
    else if (tree.type === "column" && tree.children.includes(workspace) && !nodes.some(n => n.id === "takt-row"))
      tree.children[tree.children.indexOf(workspace)] = {id:"takt-row",type:"row",children:[workspace,block]};
    else throw Error("Choose a layout with a horizontal workspace to add Takt.");
  }
  return {tree, remove:!!dock};
}

function sidebar(panel, t) {
  const root = v_flex().size_full().p(16).gap(12).bg(t.surface).text_color(t.foreground).text_size(13)
    .child(div().font_semibold().child("Takt sidebar"));
  const close = () => closeOverlay(panel.overlay);
  if (panel.problem) return root.child(div().child(panel.problem)).child(button("close","Close",close,t));
  if (!panel.installed) return root.child(div().child("Reading layouts…"));
  const name = shared("layout");
  const shipped = !!panel.installed["layout:"+name];
  let plan;
  try { plan = sidebarPlan(layout()); }
  catch (e) { return root.child(div().child(e.message)).child(button("close","Close",close,t)); }
  const action = plan.remove ? "Remove from sidebar" : "Add to sidebar";
  const buttons = h_flex().items_center().justify_end().gap(6).child(button("cancel","Cancel",close,t));
  if (plan.remove) buttons.child(button("toggle","Toggle",() => { run("layout.toggle",{id:"takt"}); close(); },t));
  buttons.child(button("apply",shipped ? "Duplicate and add" : action, cx => {
    if (shared("layout") !== name || panel.busy) return;
    const apply = () => {
      const current = sidebarPlan(layout());
      if (current.remove !== plan.remove) throw Error("The layout changed. Reopen Takt sidebar.");
      run("layout.set",{layout:current.tree});
      close();
    };
    if (!shipped) return apply();
    let copy = name+"-copy";
    for (let n=2; layouts().includes(copy); n++) copy = name+"-copy-"+n;
    panel.busy = true;
    run("layout.clone",{name,as:copy});
    // Herdr switches layouts after the command returns. Only edit the
    // requested copy once it is active, even on a slow machine.
    let attempts = 0;
    const afterSwitch = cx => {
      if (shared("layout") === copy) return apply();
      if (shared("layout") === name && ++attempts < 30) return cx.timer.after(100, afterSwitch);
      panel.problem = "Could not switch to the copy. Reopen Takt sidebar on your preferred layout.";
      cx.notify();
    };
    cx.timer.after(100, afterSwitch);
  },t).bg(t.raised));
  return root.child(div().flex_1().text_color(t.muted).child(shipped
    ? "Herdr will copy "+name+" with your settings and add Takt to the right. The copy won’t receive automatic layout updates."
    : plan.remove ? "Remove Takt from "+name+" or toggle its visibility. Other layouts stay unchanged."
    : "Show Fleet and Accounts on the right across all tabs in "+name+".")).child(buttons);
}


export default class Takt extends View {
  init(_props, cx) {
    const props = currentProps();
    if (props?.overlay) {
      this.overlay = props.overlay;
      cx.spawn(async cx => {
        try {
          this.installed = JSON.parse(await readTextFile(appHome()+"/installed.json") || "{}");
        } catch { this.problem = "Could not read the Herdr layout list."; }
        cx.notify();
      });
      return;
    }
    this.view = views.includes(props?.view) ? props.view : views[0];
    this.demo = props?.demo === true;
    this.docked = props?.docked ?? !props?.view;
    this.width = 354;
    this.token = 0;
    this.due = 0;
    this.wakes = new Map();
    this.failedWakes = new Set();
    if (checking()) return;
    // Herdr gives mod splits their folder name and has no mod icon slot.
    // Only label unnamed Takt splits, never the focused terminal or a custom title.
    cx.timer.after(200, () => {
      for (const p of panes()) {
        if (p.mod === "takt" && !p.name && p.pane) run("pane.rename", { pane: p.pane, name: "⁄⁄⁄⁄  Takt" });
      }
    });
    cx.timer.every(1000, cx => {
      if (window()?.visible && Date.now() >= this.due && !this.busy && !this.pending) {
        this.fetchData(cx);
      }
    });
  }

  reset(host, view) {
    this.hovered = this.code = this.menu = this.search = null;
    this.invalidCode = false;
    this.adjustments = new Map();
    this.logTouched = this.logOpen = this.hideIntro = false;
    this.filter = "failed";
    this.drawers = new Set();
    this.hardware = new Set();
    this.expanded = new Set();
    this.host = host;
    this.view = view;
    this.showPermissions = false;
    this.pending = this.data = this.problem = this.notice = this.login = this.accountHover = this.rename = null;
    this.busy = this.refreshing = false;
    this.due = 0;
    this.token++;
  }

  // The machine Fleet waits for on this host.
  waking() {
    return this.view === "fleet" ? this.wakes.get(this.host) : undefined;
  }

  // A wake belongs to its host, not to the tab or space on screen. It locks
  // that host's Fleet until it ends, and a failure waits there to be shown.
  wake(cx, {args, host}) {
    this.wakes.set(host, args[1]);
    this.token++;
    this.refreshing = false;
    cx.spawn(async cx => {
      let ok = false;
      try {
        ok = (await exec("takt", args, { on: host, timeout: wakeTimeout })).code === 0;
      } catch {}
      this.wakes.delete(host);
      if (!ok) this.failedWakes.add(host);
      if (this.view !== "fleet" || this.host !== host) return;
      // This read replaces one from before the wake ended.
      this.token++;
      this.busy = this.refreshing = false;
      this.due = 0;
      this.fetchData(cx);
      cx.notify();
    });
  }

  fetchData(cx, action = null) {
    if (checking() || this.busy || this.pending || (!action && this.refreshing) || this.host === undefined || target() !== this.host) return;
    if (action && (this.demo || action.host !== this.host || action.token !== this.token)) return;
    // During a wake, Fleet only loads the rows it doesn't have yet.
    if (this.waking() && (action || this.data)) return;
    if (action?.args[0] === "wake") return this.wake(cx, action);
    // A background read mustn't swallow clicks. A confirmed action takes
    // precedence over that read by advancing the request token.
    this.refreshing = !action && !!this.data;
    this.busy = !this.refreshing;
    this.problem = this.notice = null;
    const token = ++this.token, view = this.view, host = this.host;
    const opts = { on: host, timeout: 30000 };
    const failedWake = !action && view === "fleet" && this.failedWakes.delete(host);
    const started = Date.now();
    cx.spawn(async cx => {
      try {
        if (failedWake) throw new Error();
        if (action) {
          const result = await exec("takt", action.args, opts);
          if (result.code !== 0) throw new Error();
          if (this.token !== token || target() !== host) return;
          if (action.args[0] === "gc") {
            const report = JSON.parse(result.stdout);
            if (report.dry_run !== !!action.preview || !Array.isArray(report.folders)) throw new Error();
            const count = report.folders.filter(f => f.removed === true).length;
            if (action.preview && count) {
              this.pending = {
                host, token, expires: Date.now() + 30000, args: ["gc", "--json"],
                title: "Clean up expired scratch?",
                impact: count + " eligible now. Takt rechecks all folders before cleanup and leaves running sessions alone."
              };
              this.watchConfirmation(this.pending, cx);
            } else {
              this.notice = action.preview ? "No expired scratch" : "Folders removed: " + count;
            }
            return;
          }
        }
        const args = this.demo ? ["panel", "--demo", "--json", view] : ["panel", "--json", view];
        const result = await exec("takt", args, opts);
        if (result.code !== 0) throw new Error();
        const data = JSON.parse(result.stdout);
        if (data.view !== view || !Array.isArray(data.rows)) throw new Error();
        if (this.token === token && !this.pending) {
          this.data = data;
          if (this.login && !data.rows.some(r => r.reauth && r.provider === this.login.provider && r.account === this.login.account)) {
            this.login = null;
          }
          if (!this.logTouched && view === "fleet") {
            const recent = (data.log || []).filter(r => r.kind === "recent").length;
            if (recent > 0 && recent < 20) {
              this.filter = "all";
              this.toggleLog();
            }
          }
          if (!data.pending_pairs) this.code = null;
        }
      } catch {
        if (this.token !== token || this.pending) return;
        this.data = null;
        this.problem = action?.args[0] === "gc" ? "Check takt gc --dry-run on this host."
          : failedWake || action && view === "fleet" ? "Check takt status on this host before trying again."
          : action ? "Check takt accounts on this host before trying again."
          : "Can’t load " + view + ". Check the connection and run takt panel --json " + view + " on this host.";
      } finally {
        if (this.token === token) {
          this.busy = this.refreshing = false;
          // Measure from dispatch so the round trip does not add another tick.
          // Both views read local state, in milliseconds: usage itself is
          // measured about once a minute, whatever the panel asks.
          this.due = this.problem ? Date.now() + 10000 : started + 2000;
          cx.notify();
        }
      }
    });
  }

  reviewScratch(cx) {
    if (this.view !== "accounts" || !this.data || this.data.demo || this.demo) return;
    this.fetchData(cx, { host: this.host, token: this.token, args: ["gc", "--dry-run", "--json"], preview: true });
  }

  manage(action, r) {
    if (this.busy || this.pending || this.demo || !this.data || this.data.demo || this.view !== "accounts" ||
        this.host === undefined || target() !== this.host) return;
    const space = spaces().find(s => s.active && s.machine === this.host);
    if (!space?.id) return;
    if (action === "instructions") {
      run("tab.new", {space: space.id, name: "Edit AGENTS.md", argv: ["takt","accounts","edit-instructions"]});
      return;
    }
    const argv = ["takt", "accounts", "manage"];
    let name = "Add account";
    if (action !== "add") {
      if (!["login","remove","start"].includes(action) || !this.data.rows.includes(r) || !providers.includes(r.provider) ||
          typeof r.account !== "string" || !/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$/.test(r.account) || r.account === "next" ||
          (action === "login" && r.reauth !== true)) return;
      if (action === "start") {
        if (r.reauth) return;
        const command = r.provider === "cursor" ? "agent" : r.provider;
        run("tab.new", {space: space.id, name: r.title, argv: ["takt","agent","--account",r.account,"--",command]});
        return;
      }
      argv.push(action, r.provider, r.account);
      name = action === "login" ? "Sign in again" : "Remove account";
    }
    run("tab.new", {space: space.id, name, argv});
    this.login = {provider: r?.provider, account: r?.account, until: Date.now() + 120000};
    this.due = Date.now() + 2000;
  }

  // Click a name, type, press Enter. Escape or clicking away leaves the name
  // as it was. The edit outlives a refresh, so it is tied to the account,
  // never to a row object.
  startRename(r, cx) {
    if (this.pending || this.demo || !this.data || this.data.demo || this.view !== "accounts" ||
        this.host === undefined || target() !== this.host || !this.data.rows.includes(r) ||
        !providers.includes(r.provider) || typeof r.name !== "string" ||
        !/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$/.test(r.account)) return;
    const input = InputState.new({placeholder: r.name});
    input.set_value(r.name);
    const edit = this.rename = {key: r.provider + "/" + r.account, provider: r.provider, account: r.account,
      name: r.name, host: this.host, input, focused: false};
    input.on("focus", () => { edit.focused = true; });
    input.on("blur", (_, cx) => { if (edit.focused && this.rename === edit) { this.rename = null; cx.notify(); } });
    input.on("submit", (_, cx) => this.finishRename(edit, cx));
    input.focus();
    cx.timer.after(60, () => { if (this.rename === edit && !edit.focused) input.focus(); });
    cx.notify();
  }

  finishRename(edit, cx, tries = 30) {
    if (this.rename === edit) this.rename = null;
    else if (tries === 30) return;
    cx.notify();
    const name = edit.input.value().trim().replace(/\s+/g, " ");
    if (!name || name === edit.name || this.pending || this.view !== "accounts" || target() !== edit.host || this.host !== edit.host) return;
    if (!/^[\p{L}\p{N} ._+()/-]{1,48}$/u.test(name)) {
      this.notice = "Names take letters, digits, spaces and . _ + ( ) / -";
      return;
    }
    // Wait for a previous action to finish before renaming.
    if (this.busy) {
      if (tries > 0) cx.timer.after(100, cx => this.finishRename(edit, cx, tries - 1));
      return;
    }
    this.fetchData(cx, {host: this.host, token: this.token, args: ["accounts", "rename", edit.provider, edit.account, name]});
  }

  askPermission(p, cx) {
    if (this.busy || this.pending || this.demo || this.data?.demo || this.view !== "accounts" ||
        target() !== this.host || !this.data?.permissions?.includes(p) || !p.supported ||
        typeof p.skip !== "boolean" || !/^[a-z][a-z0-9-]*$/.test(p.id)) return;
    this.pending = {
      token: this.token, host: this.host, expires: Date.now() + 30000,
      title: (p.skip ? "Use default permissions for " : "Skip permissions for ") + p.name + "?",
      impact: p.skip ? "New sessions will use the agent’s defaults." :
        "New sessions can run commands and edit files without asking." + (p.id === "codex" ? " This also disables the Codex sandbox." : ""),
      args: ["accounts","skip-permissions",p.id,p.skip ? "off" : "on"]
    };
    this.watchConfirmation(this.pending,cx);
    cx.notify();
  }

  permissions(content, t) {
    content.child(div().py(10).font_semibold().child("Skip permissions"))
      .child(div().text_size(12).text_color(t.muted).child("Applies to new sessions on " + (this.host === null ? "this computer" : this.host) + ". Agents can run commands and edit files without asking."));
    for (const p of this.data.permissions) {
      const row = h_flex().flex_none().items_center().py(10).border_b(1).border_color(t.border).child(label(p.name).flex_1());
      if (p.supported) {
        const rail = h_flex().w(25).h(14).px(2).rounded(7).items_center().bg(p.skip ? t.accent : t.muted);
        if (p.skip) rail.justify_end();
        rail.child(div().size(10).rounded(5).bg(t.surface));
        row.child(Switch.new("skip-"+p.id).checked(p.skip).accessibility_label("Skip permissions for "+p.name)
          .cursor_pointer().on_change((_,cx) => this.askPermission(p,cx)).child(rail));
      } else row.child(label("Agent defaults").text_size(12).text_color(t.muted));
      content.child(row);
    }
  }

  ask(r, auto, cx) {
    if (this.busy || this.demo || this.data?.demo || this.view !== "accounts" ||
        target() !== this.host || !this.data?.rows.includes(r) || !providers.includes(r.provider)) return;
    if (auto ? typeof r.auto !== "boolean" : !r.switch || !/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$/.test(r.account)) return;
    const mode = r.auto ? "off" : "on";
    this.pending = {
      token: this.token, host: this.host, impact: r.impact, expires: Date.now() + 30000,
      title: auto ? "Turn " + mode + " automatic account switching for " + r.title + "?"
        : "Switch " + r.title + " to " + (r.subtitle || r.account) + "?",
      args: auto ? ["accounts", "auto", r.provider, mode] : ["accounts", "use", r.provider, r.account]
    };
    this.watchConfirmation(this.pending, cx);
    cx.notify();
  }

  // A split in another space stops rendering. Check the target during
  // confirmation only, so returning to that split cannot revive a prompt.
  watchConfirmation(action, cx) {
    cx.timer.after(200, cx => {
      if (this.pending !== action) return;
      if (target() !== action.host || Date.now() >= action.expires) {
        this.pending = null;
        this.due = 0;
        cx.notify();
      } else {
        this.watchConfirmation(action, cx);
      }
    });
  }

  confirmation(t) {
    const action = this.pending;
    return v_flex().flex_none().p(12).gap(6).rounded(10).bg(t.raised)
      .child(div().font_semibold().child(action.title))
      .child(div().text_size(12).text_color(t.muted).child(hostName(action.host)))
      .when(!!action.impact, el => el.child(div().text_size(12).child(action.impact)))
      .child(h_flex().justify_end().gap(6)
        .child(button("cancel", "Cancel", cx => { this.pending = null; cx.notify(); }, t))
        .child(button("confirm", "Confirm", cx => {
          if (this.pending !== action) return;
          this.pending = null;
          if (Date.now() < action.expires) this.fetchData(cx, action);
          cx.notify();
        }, t).text_color(t.accent).bg(t.background)));
  }

  machineAction(m, title, args, cx) {
    if (this.demo || this.data?.demo || this.busy || this.pending || this.view !== "fleet" ||
        target() !== this.host || !this.data?.rows.includes(m) || m.kind !== "machine" ||
        !/^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(m.title)) return;
    this.confirmFleet(title + " on " + m.title + "?", args, cx);
  }

  eventAction(r, action, cx) {
    if (!this.data?.panel_actions || !this.data.log?.includes(r) || r.kind !== "event" ||
        !/^[1-9][0-9]*$/.test(r.id) || !(action === "dismiss" || (action === "retry" && r.retryable))) return;
    this.confirmFleet((action === "retry" ? "Retry " : "Dismiss ") + r.title + "?", ["panel",action,r.id], cx);
  }

  confirmFleet(title, args, cx) {
    if (this.demo || !this.data || this.data.demo || this.busy || this.waking() || this.pending || this.view !== "fleet" ||
        target() !== this.host) return;
    this.pending = {
      host: this.host, token: this.token, expires: Date.now() + 30000,
      title, impact: "takt " + args.join(" "), args
    };
    this.watchConfirmation(this.pending, cx);
    cx.notify();
  }

  openMenu(m) {
    this.menu = this.menu === m.title ? null : m.title;
    this.adjustments.clear();
    if (!this.menu) return;
    const h = m.host;
    for (const [key, value] of [["interactive-cores",h.keep_cores],["interactive-mem",h.keep_mem],["auto-sleep-after",Math.round(h.sleep_after/60)]]) {
      this.adjustments.set(key, InputState.new({placeholder:String(value)}));
    }
  }

  settings(m, t) {
    const h = m.host;
    const box = v_flex().flex_none().gap(6).p(10).bg(t.raised).rounded(8).text_size(12);
    const toggle = (name, key, on, reason) => {
      const mode = on ? "off" : "on";
      const title = "Turn " + name + " " + mode;
      box.child(h_flex().items_center().gap(6)
        .child(label(name).flex_1())
        .child(reason ? label("Unavailable").text_color(t.muted) :
          button(key, on ? "On" : "Off", cx => this.machineAction(m, title,
            ["machine", "set", m.title, "--" + key, mode], cx), t).bg(t.background).text_color(on ? t.green : t.muted)));
      if (reason) box.child(div().text_color(t.muted).child(reason));
    };
    const adjust = (key, name, suffix) => {
      const input = this.adjustments.get(key);
      box.child(h_flex().items_center().gap(4)
        .child(label(name).flex_1())
        .child(Input.new(input).w(58).h(25).px(4).rounded(4).bg(t.background))
        .child(button(key+"-apply", "Set", cx => {
          const raw = input.value().trim();
          if (!/^[0-9]{1,7}$/.test(raw)) return;
          const amount = raw + suffix;
          this.machineAction(m, "Set " + name + " to " + raw, ["machine","set",m.title,"--"+key,amount],cx);
        }, t))
        .child(button(key+"-reset", "Reset", cx => this.machineAction(m, "Reset " + name,
          ["machine","set",m.title,"--"+key,"default"],cx),t)));
    };
    toggle("Take jobs", "jobs", !h.paused);
    if (!h.coordinator) {
      toggle("Auto-sleep", "auto-sleep", h.auto_sleep, h.sleep_block);
      if (!h.sleep_block) adjust("auto-sleep-after","Idle minutes","m");
    }
    toggle("Interactive", "interactive", h.interactive);
    adjust("interactive-cores","Keep cores", "");
    adjust("interactive-mem","Keep MB", "M");
    for (const c of h.runs || []) {
      const key = {windows_vms:"windows", macos_vms:"macos", linux_vm:"linux-vm"}[c.key];
      if (typeof key === "string") toggle(c.label, key, c.on, c.why_not);
    }
    // Trust comes last: it is set once, if ever.
    if (!h.coordinator) toggle("Trusted", "trusted", h.submit);
    const actions = h_flex().gap(6);
    if (h.online) actions.child(button("check", "Check again", cx =>
      this.machineAction(m, "Check readiness", ["machine", "check", m.title], cx), t).bg(t.background));
    if (h.online && !h.coordinator && !h.sleep_block) actions.child(button("sleep", "Sleep", cx =>
      this.machineAction(m, "Request sleep", ["sleep", m.title], cx), t).bg(t.background));
    if (this.data.panel_actions) {
      const group = this.data.rows.filter(r => r.kind === "machine" && r.group === m.group);
      const idx = group.indexOf(m);
      if (idx > 0) actions.child(button("up", "↑", cx => this.machineAction(m, "Move up", ["panel","up",m.title],cx), t).tooltip("Move up"));
      if (idx >= 0 && idx < group.length - 1) actions.child(button("down", "↓", cx => this.machineAction(m, "Move down", ["panel","down",m.title],cx), t).tooltip("Move down"));
    }
    return box.child(actions.flex_wrap());
  }

  job(j, t, width = this.width) {
    const key = j.kind + "-" + j.id;
    const card = this.expanded.has(key) ? expandedJob(j,width,t) : jobCard(j,width,t);
    if (!j.id) return card;
    return v_flex().id(key).flex_none().cursor_pointer()
      .on_click((_, cx) => {
        if (this.expanded.has(key)) this.expanded.delete(key);
        else this.expanded.add(key);
        cx.notify();
      }).child(card);
  }

  toggleLog() {
    this.logTouched = true;
    this.logOpen = !this.logOpen;
    if (this.logOpen && !this.search) {
      this.search = InputState.new({placeholder:"Filter by job, project, machine, agent…"});
      this.search.on("change", (_, cx) => cx.notify());
    }
  }

  filteredLog() {
    const q = this.search?.value().trim().toLowerCase() || "";
    return (this.data.log || []).filter(r =>
      (this.filter === "all" || this.filter === r.badge || (this.filter === "failed" && (r.badge === "lost" || r.badge === "interrupted"))) &&
      [r.title,r.detail,r.badge,r.machine].join(" ").toLowerCase().includes(q)).sort((a,b) => b.at-a.at);
  }

  eventLog(t) {
    const matches = this.filteredLog();
    const box = v_flex().flex_none().gap(6).mt(12).p(10).border_1().border_color(t.border).rounded(8);
    const summary = logSummary(this.data.log || [], matches, this.filter);
    box.child(h_flex().id("log").items_center().gap(6).cursor_pointer().on_click((_,cx) => {
      this.toggleLog();
      cx.notify();
    }).child(label((this.logOpen ? "▾ " : "▸ ") + "Event log").font_semibold())
      .child(label(summary).tooltip(summary).flex_1().text_right().text_size(11).text_color(t.muted)));
    if (!this.logOpen) return box;
    const wide = this.width > 640;
    const filters = wide ? h_flex().justify_between().items_center() : v_flex();
    const search = Input.new(this.search).h(30).flex_none().px(8).rounded(6)
      .border_1().border_color(t.border).bg(t.surface).text_color(t.foreground);
    if (wide) search.w(250);
    filters.gap(6).child(search).child(h_flex().flex_wrap().gap(4)
      .children(["All","Done","Failed","Cancelled"].map(name =>
        button("filter-"+name, name, cx => { this.filter = name.toLowerCase(); cx.notify(); }, t)
          .border_1().border_color(t.border).text_size(11)
          .when(this.filter === name.toLowerCase(), el => el.bg(t.raised).text_color(t.amber)))));
    box.child(filters);
    if (!matches.length) box.child(label("No matching jobs").text_color(t.muted));
    for (const j of matches) {
      const time = new Date(j.at).toTimeString().slice(0,8);
      if (j.kind === "event") {
        const card = v_flex().gap(3).py(6).child(label(j.title + " · " + time).text_color(t.amber)).child(div().child(j.detail));
        if (this.data.panel_actions && !this.demo) card.child(h_flex().gap(6)
          .when(!!j.retryable, el => el.child(button("retry-"+j.id,"Retry now",cx => this.eventAction(j,"retry",cx),t)))
          .child(button("dismiss-"+j.id,"Dismiss",cx => this.eventAction(j,"dismiss",cx),t)));
        box.child(card);
      }
      else box.child(this.job(j,t,this.width - (this.width > 980 ? 56 : this.width < 300 ? 20 : 32) - 22));
    }
    return box;
  }

  fleet(content, t) {
    const rows = this.data.rows;
    const hosts = rows.filter(r => r.kind === "machine");
    const running = rows.filter(r => r.kind === "job");
    const queue = rows.filter(r => r.kind === "queue");
    const summary = running.length + " running · " + queue.length + " queued";
    const counts = h_flex().flex_none().items_center().flex_wrap().justify_between().gap(4).text_size(12)
      .child(label(summary).font_semibold())
      .child(label(this.data.wait || "").text_color(t.muted));
    content.child(counts);
    if (this.data.draining) content.child(div().text_color(t.amber).child("Draining · no new jobs start"));
    if (this.data.pending_pairs) {
      const pairs = v_flex().flex_none().gap(5).p(10).mt(8).rounded(8).bg(t.raised)
        .child(label(this.data.pending_pairs + " waiting to join").text_color(t.amber));
      if (!this.data.admin) pairs.child(div().child("This machine isn't trusted. Review on another."));
      else if (!this.code) pairs.child(button("review-pair","Review request",cx => {
        this.code = InputState.new({placeholder:"Code on the joining machine"});
        cx.notify();
      },t));
      else {
        const decide = (action, cx) => {
          const code = this.code.value().trim().toUpperCase();
          if (!/^[A-Z2-9]{3}-?[A-Z2-9]{3}$/.test(code)) { this.invalidCode = true; cx.notify(); return; }
          this.invalidCode = false;
          this.code = null;
          this.confirmFleet(action === "approve" ? "Allow the machine with this code to join?" : "Deny this request?",[action,code],cx);
        };
        pairs.child(div().text_size(12).child("Enter the code from the machine you want to join."))
          .child(Input.new(this.code).h(32).px(6).rounded(5).bg(t.background))
          .when(!!this.invalidCode, el => el.child(div().child("Use the six characters shown by the installer.")))
          .child(h_flex().gap(6).child(button("deny","Deny",cx => decide("deny",cx),t))
            .child(button("approve","Approve",cx => decide("approve",cx),t)));
      }
      content.child(pairs);
    }
    const needs = hosts.flatMap(m => (m.host?.needs || []).map(item => m.title + " · " + item));
    if (needs.length) content.child(v_flex().flex_none().p(10).gap(4).mt(8).rounded(8).bg(t.raised)
      .child(label("Needs you").text_color(t.amber).font_semibold())
      .children(needs.map(item => div().text_size(12).child(item))));
    if (this.data.git_fix) content.child(div().text_color(t.amber).child(this.data.git_fix));
    if (!this.hideIntro && (hosts.length === 1 || !(queue.length || running.length || this.data.log?.length)) && hosts.length) {
      content.child(v_flex().flex_none().gap(5).p(10).mt(8).rounded(8).bg(t.raised)
        .child(h_flex().items_center().child(label("Your fleet is running on " + (hosts.find(m => m.host?.coordinator) || hosts[0]).title).flex_1())
          .child(button("hide", "Hide", cx => {this.hideIntro=true;cx.notify();}, t)))
        .child(div().child("1  Run a first job: takt run -- echo hello"))
        .child(div().child("2  Add a machine: takt join <host>"))
        .child(div().child(this.data.taught ? "3  Start a new agent session." : "3  Teach your agents Takt: takt skill install")));
    }
    const wide = this.width > 980;
    const queueWidth = 320;
    const width = this.width - (wide ? 56 + queueWidth + 28 : this.width < 300 ? 20 : 32);
    const lanes = v_flex().min_w(0);
    for (const m of hosts) lanes.child(lane(this, m, running.filter(j => j.machine === m.title), width, t));
    for (const j of running) if (!hosts.some(m => m.title === j.machine)) lanes.child(this.job(j,t,width));
    // Keep a slot for the first job so neither the lanes nor the log jumps.
    const rowWidth = wide ? queueWidth - 15 : width;
    const waiting = v_flex().gap(4).py(9)
      .child(h_flex().h(28).items_center().text_color(t.muted).text_size(12)
        .px(10).gap(10)
        .child(label("QUEUE  "+queue.length).flex_1().font_semibold())
        .child(label(queue.length ? "Waiting for" : "").w(reasonWidth(rowWidth)).text_size(11))
        .child(label(queue.length ? "Waited" : "").w(51).text_right().text_size(11)));
    if (!queue.length) waiting.child(h_flex().h(32).items_center().text_color(t.muted).text_size(12).child("No jobs waiting"));
    for (const j of queue) waiting.child(this.job(j,t,rowWidth));
    if (wide) content.child(h_flex().flex_none().gap(28).items_start()
      .child(lanes.flex_1()).child(waiting.w(queueWidth).pl(14).border_l(1).border_color(t.border)));
    else content.child(lanes.flex_none()).child(waiting.flex_none());
    content.child(this.eventLog(t));
  }

  row(r, i, slim, t) {
    const provider = providers.includes(r.provider);
    const tint = provider ? t.tint(r.provider) : t.accent;
    const icon = r.provider === "agy" ? "antigravity" : r.provider;
    const editable = !this.demo && !this.data.demo && !this.busy && !this.pending;
    const item = v_flex().flex_none().gap(5).py(13).border_b(1).border_color(t.border);
    const top = h_flex().items_center().gap(8);
    if (provider) {
      const key = r.provider + "/" + r.account;
      // Any profile can be removed: the host switches away from a selected
      // one, and signs the agent out when it is the last.
      const removable = true;
      const avatar = h_flex().id("avatar-" + key).size(22).flex_none().items_center().justify_center();
      if (editable) {
        avatar.on_hover((over,cx) => {
          if (over) this.accountHover = key;
          else if (this.accountHover === key) this.accountHover = null;
          cx.notify();
        }).tooltip("Remove account…");
        if (removable) avatar.cursor_pointer().on_click(() => this.manage("remove",r));
      }
      if (editable && this.accountHover === key)
        avatar.child(div().text_size(20).text_color(removable ? t.amber : t.muted).child("×"));
      else if (icon === "codex") avatar.child(image("icons/codex.svg").size(21));
      else avatar.child(svg("icons/" + icon + ".svg").size(21).text_color(tint));
      top.child(avatar);
    }
    // Auto switch belongs to the provider. Keep selection and manual
    // actions beside the profile, even when the first row is inactive.
    const heading = h_flex().items_center().gap(6)
      .child(label(r.title).flex_1().text_size(13.5).font_semibold());
    if (editable && typeof r.auto === "boolean") {
      const rail = h_flex().w(25).h(14).px(2).rounded(7).items_center().bg(r.auto ? t.accent : t.muted);
      if (r.auto) rail.justify_end();
      rail.child(div().size(10).rounded(5).bg(t.surface));
      heading.child(Switch.new("auto-" + r.provider).checked(r.auto).accessibility_label("Auto switch " + r.title)
        .cursor_pointer().tooltip("Switch accounts when " + r.title + " reaches its usage limit")
        .on_change((_,cx) => this.ask(r,true,cx))
        .child(h_flex().items_center().gap(6).text_size(11.5).text_color(t.muted).child("Auto switch").child(rail)));
    }
    const profile = h_flex().items_center().gap(5).min_h(23);
    if (r.highlight) profile.child(div().text_size(13).font_semibold().text_color(t.green)
      .accessibility_label("Selected account").tooltip("Selected account").child("✓"));
    const naming = provider && !this.pending && this.rename?.key === r.provider + "/" + r.account;
    const canRename = !naming && editable && provider && typeof r.name === "string";
    const named = (canRename ? div().id("name-" + r.provider + "/" + r.account).min_w(0).truncate() : div().min_w(0).truncate())
      .child(r.subtitle || r.account).flex_1().text_size(12).text_color(r.highlight ? t.foreground : t.muted);
    if (naming) {
      const edit = this.rename;
      profile.child(div().flex_1().min_w(0).on_key_down((e, cx) => {
        if (e.key !== "escape" || this.rename !== edit) return;
        this.rename = null;
        cx.stop_propagation();
        cx.notify();
      }).child(Input.new(edit.input).h(22).px(4).rounded(4).bg(t.background).text_size(12)));
    } else if (canRename) {
      profile.child(named.cursor_pointer().tooltip("Rename").on_click((_, cx) => this.startRename(r, cx)));
    } else profile.child(named);
    if (editable && r.reauth) profile.child(button("reauth-" + i, "Sign in again", () => this.manage("login",r), t).h(22).bg(t.raised));
    else if (editable && r.switch) profile.child(button("switch-" + i, "Switch", cx => this.ask(r, false, cx), t).h(22).bg(t.raised));
    if (editable && !r.reauth) profile.child(button("start-" + i, svg("icons/shell.svg").size(14).text_color(t.muted), () => this.manage("start",r), t)
      .h(22).tooltip("Start " + r.title + " with this account").accessibility_label("Start " + r.title + " with " + r.account));
    top.child(v_flex().min_w(0).flex_1().child(heading).child(profile));
    item.child(top);
    if (typeof r.credits === "number") item.child(label(thousands(r.credits) + " credits left").text_size(12).text_color(t.foreground));
    for (const m of r.meters ?? []) item.child(meter(m, tint, slim, t));
    if (r.detail) item.child(label(r.detail).tooltip(r.hint || r.detail).text_size(12).text_color(t.muted));
    if (r.warning) item.child(div().text_size(12).text_color(t.amber).child(r.warning));
    return item;
  }

  render(cx) {
    if (this.overlay) return sidebar(this,palette());
    const host = target();
    if (this.host !== host) {
      this.reset(host, this.view);
      this.fetchData(cx);
    }
    const t = palette(), slim = this.width < 300;
    const wideHeader = this.width > 980;
    const [dot, status] = liveState(this, t);
    const content = v_flex().id("list-" + this.view).absolute().inset_0().overflow_y_scroll().px(slim ? 10 : wideHeader ? 28 : 16);
    if (this.pending) content.child(this.confirmation(t));
    const waking = this.waking() && "Waking " + this.waking() + "…";
    const message = this.problem ?? waking ?? this.data?.empty ?? (host === undefined ? "Choose a Herdr space to see Takt." : null);
    const settings = this.view === "accounts" && !this.demo && !this.data?.demo && !!this.data?.permissions?.length;
    // The account actions sit in one toolbar under the tabs: the instructions
    // every agent reads on the left, then add, permissions and cleanup. The
    // bar at the bottom only reports.
    const real = this.view === "accounts" && !!this.data && !this.demo && !this.data.demo && !this.pending;
    const icon = (id, file, tip, click) => button(id, svg("mods/takt/icon-" + file + ".svg").size(15), click, t)
      .w(28).px(0).text_color(t.muted).tooltip(tip).accessibility_label(tip);
    const tools = h_flex().flex_none().items_center().gap(4).pt(9).px(slim ? 8 : wideHeader ? 26 : 14);
    if (real && !this.showPermissions)
      tools.child(button("instructions", "Edit AGENTS.md", () => this.manage("instructions"), t).bg(t.raised)
        .tooltip("The instructions every agent reads on " + (this.host === null ? "this computer" : this.host)));
    tools.child(div().flex_1());
    if (real && !this.showPermissions && !this.busy) {
      const add = this.width >= 470
        ? button("add-account", h_flex().items_center().gap(5).child(svg("mods/takt/icon-add.svg").size(14)).child("Add account"), () => this.manage("add"), t).bg(t.raised)
        : icon("add-account", "add", "Add account", () => this.manage("add")).bg(t.raised).text_color(t.foreground);
      tools.child(add);
    }
    if (real && settings) tools.child(this.showPermissions
      ? button("permissions", "Done", cx => { this.showPermissions = false; cx.notify(); }, t).bg(t.raised)
      : icon("permissions", "settings", "Permissions", cx => { this.showPermissions = true; cx.notify(); }));
    if (real && !this.showPermissions && !this.busy)
      tools.child(icon("scratch", "clean", "Clean scratch: review expired folders before cleanup", cx => this.reviewScratch(cx)));
    if (!this.pending && settings && this.showPermissions) this.permissions(content,t);
    if (!this.pending && !(settings && this.showPermissions)) {
      // A read that fails during a wake doesn't hide what Fleet waits for.
      for (const text of [this.problem && waking, message])
        if (text) content.child(div().py(18).text_color(text === this.problem ? t.amber : t.muted).child(text));
    }
    // Fleet without workers still has join requests, the queue and the event log.
    if (!this.pending && !(settings && this.showPermissions) && this.data) {
      if (this.view === "fleet" && this.data.rows.every(r => r.kind)) this.fleet(content, t);
      else this.data.rows.forEach((r, i) => content.child(this.row(r, i, slim, t)));
    }
    return v_flex().id("takt").size_full().min_h(0).overflow_hidden().bg(t.surface)
      .text_color(t.foreground).text_size(13)
      .on_size_change((s, cx) => { this.width = s.width; cx.notify(); })
      .child(h_flex().flex_none().pt(wideHeader ? 16 : 8).px(slim ? 8 : wideHeader ? 26 : 14).gap(2).items_center()
        .when(this.docked, el => el.child(div().mr(6).tooltip("Takt").child(image("mods/takt/mark-" + (t.dark ? "dark" : "light") + ".svg").size(24))))
        .children(views.map(view =>
        button(view, view[0].toUpperCase() + view.slice(1), cx => {
          if (view === this.view) return;
          this.reset(target(), view);
          this.fetchData(cx);
          cx.notify();
        }, t).flex_1().h(30).when(this.view === view, e => e.bg(t.raised).font_semibold())
          .when(this.view !== view, e => e.text_color(t.muted))))
        .child(div().flex_none().ml(8).size(7).rounded(4).bg(dot).tooltip(status))
        .pb(wideHeader ? 16 : 8).border_b(1).border_color(t.border))
      .when(real, root => root.child(tools))
      .child(div().flex_1().min_h(0).relative().mt(9).child(content))
      .when(this.view === "accounts", root => root.child(h_flex().flex_none().px(15).h(37).items_center().gap(6).border_t(1).border_color(t.border).text_size(12)
        .child(label(this.notice || this.data?.summary || (this.busy ? "Loading…" : "")).flex_1().text_color(t.muted))
        .when(this.demo || !!this.data?.demo, el => el.child(div().text_color(t.amber).child("Demo")))));
  }
}
