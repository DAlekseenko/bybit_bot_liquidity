'use strict';
// Находит обязательный элемент страницы по его идентификатору.
const el = id => document.getElementById(id);
const meta = document.body.dataset;
const fmt = new Intl.DateTimeFormat('ru-RU', {timeZone:'UTC', dateStyle:'short', timeStyle:'short'});
const integers = new Intl.NumberFormat('ru-RU');
const reasons = {
  outside_source_range:'Период выходит за границы прогона', empty_period:'Период пуст',
  no_equity_observations:'Нет оценок equity', no_hourly_samples:'Нет часовых наблюдений',
  missing_hourly_sample:'В часовом ряду есть пропуски', missing_opening_equity:'Нет начальной оценки equity',
  non_positive_opening_equity:'Начальная equity неположительна', funding_coverage_unverified:'Полнота funding не подтверждена',
  no_funding_observations:'В периоде нет наблюдений funding'
};
// Переводит код недоступности метрики из API в подпись для посетителя.
const reason = code => reasons[code] || (code ? 'Данные недоступны' : '');
// Форматирует время наблюдения в UTC.
const stamp = value => fmt.format(new Date(value));
// Округляет точную дробь целочисленной арифметикой только для отображения.
function amount(value, suffix = '', precision = 2, multiplier = 1n) {
  if (!value) return 'Нет данных';
  const n = BigInt(value.numerator) * multiplier, d = BigInt(value.denominator), scale = 10n ** BigInt(precision);
  const rounded = ((n < 0n ? -n : n) * scale * 2n + d) / (2n * d);
  const fraction = String(rounded % scale).padStart(precision, '0');
  return (n < 0n && rounded ? '−' : '') + integers.format(rounded / scale) + (precision ? ',' + fraction : '') + suffix;
}
// Показывает округлённую величину и сохраняет исходную дробь в подсказке.
function put(node, value, why, suffix, precision, multiplier) {
  node.textContent = value ? amount(value, suffix, precision, multiplier) : 'Нет данных';
  node.title = value ? value.numerator + ' / ' + value.denominator : reason(why);
  node.setAttribute('aria-label', node.textContent + (node.title ? ', ' + node.title : ''));
  if (!value && why) node.textContent += ' · ' + reason(why);
}
let samples = [];
// Рисует часовые оценки капитала и прерывает линию при пропущенных часах.
function plot() {
  const canvas = el('plot'), rect = canvas.getBoundingClientRect(), ratio = window.devicePixelRatio || 1;
  if (!rect.width || !rect.height) return;
  canvas.width = Math.round(rect.width * ratio); canvas.height = Math.round(rect.height * ratio);
  const c = canvas.getContext('2d');
  c.scale(ratio, ratio);
  if (!samples.length) return;
  const points = samples.map(p => ({t:Date.parse(p.at), n:BigInt(p.equity_usdt.numerator), d:BigInt(p.equity_usdt.denominator)}));
  let low = points[0], high = low;
  for (const p of points) { if (p.n * low.d < low.n * p.d) low = p; if (p.n * high.d > high.n * p.d) high = p; }
  const span = high.n * low.d - low.n * high.d, duration = points.at(-1).t - points[0].t;
  // Форматирует подпись оси капитала в USDT.
  const axisValue = p => amount({numerator:p.n,denominator:p.d}, '', 2);
  c.font='14px system-ui'; c.fillStyle='#4b6173'; c.textBaseline='middle';
  const gutter = Math.min(rect.width*.4, Math.max(c.measureText(axisValue(low)).width,c.measureText(axisValue(high)).width)+12);
  // Проецирует точное отношение на ограниченный диапазон координат графика.
  const coords = p => [gutter + (rect.width-gutter-4)*(duration ? (p.t-points[0].t)/duration : .5),
    rect.height-9-(rect.height-18)*(span ? Number(((p.n*low.d-low.n*p.d)*high.d*100000n)/(p.d*span))/100000 : .5)];
  c.fillText(axisValue(low),0,coords(low)[1],gutter-6);
  if (span) c.fillText(axisValue(high),0,coords(high)[1],gutter-6);
  c.strokeStyle = '#cedae2'; c.lineWidth = 1;
  for (const y of [9, rect.height/2, rect.height-9]) { c.beginPath(); c.moveTo(gutter,y); c.lineTo(rect.width,y); c.stroke(); }
  c.strokeStyle = '#117180'; c.fillStyle = '#117180'; c.lineWidth = 2.5; c.beginPath();
  for (let i=0; i<points.length; i++) {
    const [x,y] = coords(points[i]);
    if (!i || Math.floor(points[i].t/3600000)-Math.floor(points[i-1].t/3600000)>1) c.moveTo(x,y); else c.lineTo(x,y);
  }
  c.stroke();
  for (const p of points) { const [x,y]=coords(p); c.beginPath(); c.arc(x,y,2,0,Math.PI*2); c.fill(); }
}
// Показывает метрики, оценки и исполнения одного проверенного периода.
function show(data) {
  const eq = data.equity, source = data.source, dd = data.hourly_drawdown;
  el('opening-base').textContent = eq.opening ? 'Equity в начале периода · '+amount(eq.opening.equity_usdt,' USDT') : '';
  el('source').textContent = 'Датасет ' + source.dataset_id + ' · ' + source.environment + ' · Источник загружен ' + stamp(source.source_loaded_at) + ' UTC' + (source.stale ? ' · Данные устарели' : '');
  put(el('closing'), eq.closing?.equity_usdt, eq.reason, ' USDT');
  put(el('returns'), data.return_ratio.value, data.return_ratio.reason, ' %', 2, 100n);
  put(el('drawdown'), dd.value?.ratio, dd.reason, ' %', 2, 100n);
  for (const [id,key] of [['pnl','pnl_usdt'], ['fees','fees_usdt'], ['observed','observed_funding_usdt'], ['funding','funding_usdt']]) put(el(id), data[key].value, data[key].reason, ' USDT');
  samples = eq.observations;
  el('quality').textContent = reason(eq.reason);
  el('first').textContent = samples.length ? stamp(samples[0].at) + ' UTC' : '';
  el('last').textContent = samples.length ? stamp(samples.at(-1).at) + ' UTC' : '';
  const observations = document.createDocumentFragment();
  for (const p of samples) {
    const li=document.createElement('li'); li.textContent=stamp(p.at)+' UTC · '+amount(p.equity_usdt,' USDT');
    li.title=p.equity_usdt.numerator+' / '+p.equity_usdt.denominator; observations.append(li);
  }
  el('points').replaceChildren(observations);
  const fills = data.simulated_fills;
  el('trades-state').textContent = reason(fills.reason) || (fills.observations.length ? '' : 'Исполнений за этот период нет');
  const rows = document.createDocumentFragment();
  for (const f of fills.observations) {
    const row = document.createElement('tr');
    for (const text of [stamp(f.at), f.symbol, f.side === 'BUY' ? 'Покупка' : 'Продажа']) row.insertCell().textContent = text;
    for (const [v,p] of [[f.quantity,8], [f.execution_price,4], [f.fee_usdt,6]]) put(row.insertCell(),v,'','',p);
    rows.append(row);
  }
  el('trades').replaceChildren(rows);
  el('results').hidden = false; plot();
}
// Запрашивает период в UTC и сообщает об ошибке загрузки или ввода.
async function update(event) {
  event?.preventDefault();
  const button = el('period').querySelector('button');
  if (button.disabled) return;
  const from = new Date(el('from').value+'Z'), to = new Date(el('to').value+'Z');
  el('results').hidden = true; el('source').textContent = '';
  if (!Number.isFinite(+from) || !Number.isFinite(+to) || from > to) { el('status').textContent='Конец периода не может предшествовать началу'; return; }
  button.disabled = true; el('status').textContent = 'Загрузка отчёта…';
  try {
    const query = new URLSearchParams({mode:'backtest', run:meta.run, from:from.toISOString(), to:to.toISOString()});
    const response = await fetch('/api/v1/performance?'+query, {cache:'no-store',credentials:'same-origin'});
    if (!response.ok) throw new Error([401,403].includes(response.status) ? 'Нет доступа к прогону' : 'Отчёт за этот период недоступен');
    show(await response.json()); el('status').textContent = '';
  } catch (error) { el('status').textContent = error.message || 'Не удалось загрузить отчёт'; }
  finally { button.disabled = false; }
}
el('from').value = new Date(meta.start).toISOString().slice(0,-1);
el('to').value = new Date(meta.end).toISOString().slice(0,-1);
el('period').addEventListener('submit', update);
new ResizeObserver(plot).observe(el('plot'));
update();
