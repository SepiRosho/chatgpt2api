/**
 * 界面多语言：源文本为中文，切换到其他语言时在运行时翻译。
 * - t(text)：翻译 JS 中直接使用的文本（例如画布上的图表标签）。
 * - 其余文本由 MutationObserver 在渲染进 DOM 时翻译（文本节点与 placeholder / title / aria-label / data-tip / alt 属性）。
 * - 用户内容（对话、提示词等）加 data-no-i18n 跳过；.markdown、pre、code、textarea 的正文不翻译。
 * 词典见 i18n.en.js：exact 为整句匹配，patterns 处理带变量的句子，words 用于兜底逐词替换。
 */
import EN from "./i18n.en.js";

const STORAGE_KEY = "chatgpt2api_lang";
const LANGS = { zh: "中文", en: "English" };
const CJK = /[一-鿿，：；。（）、？！「」]/;
const ATTRS = ["placeholder", "title", "aria-label", "data-tip", "alt"];
const SKIP_TREE = "script,style,svg,.markdown,[data-no-i18n]";
const SKIP_TEXT = "pre,code,textarea";
const PUNCTUATION = { "，": ", ", "：": ": ", "；": "; ", "。": ". ", "（": " (", "）": ") ", "、": ", ", "？": "? ", "！": "! ", "「": "“", "」": "”" };

function storedLang() {
  try {
    return localStorage.getItem(STORAGE_KEY);
  } catch {
    return null;
  }
}

/** 当前语言：优先使用用户选择，否则跟随浏览器语言（中文浏览器显示中文，其余显示英文）。 */
export const lang = LANGS[storedLang()] ? storedLang() : (navigator.language || "").toLowerCase().startsWith("zh") ? "zh" : "en";
export const languages = LANGS;

export function setLang(value) {
  try {
    localStorage.setItem(STORAGE_KEY, value);
  } catch {
    // 无法持久化时仍然刷新，本次会话按浏览器语言显示
  }
  location.reload();
}

const dict = lang === "en" ? EN : null;
const cache = new Map();

/** 兜底：逐段替换词典中已知的中文词，并把全角标点换成半角。 */
function fallback(text) {
  return text
    .replace(/[一-鿿]+/g, (run) => dict.words[run] ?? dict.exact[run] ?? run)
    .replace(/[，：；。（）、？！「」]/g, (mark) => PUNCTUATION[mark])
    .replace(/ {2,}/g, " ")
    .replace(/ ([,.;:)])/g, "$1")
    .trim();
}

/** 翻译一段文本；当前为中文或文本不含中文时原样返回。 */
export function t(text) {
  if (!dict || typeof text !== "string" || !CJK.test(text)) return text;
  const cached = cache.get(text);
  if (cached !== undefined) return cached;
  const core = text.trim();
  let result = dict.exact[core];
  if (result === undefined) {
    for (const [pattern, render] of dict.patterns) {
      const match = core.match(pattern);
      if (match) {
        result = render(t, ...match.slice(1));
        break;
      }
    }
  }
  result = text.slice(0, text.indexOf(core)) + (result ?? fallback(core)) + text.slice(text.indexOf(core) + core.length);
  if (cache.size > 5000) cache.clear();
  cache.set(text, result);
  return result;
}

function translateText(node) {
  const parent = node.parentElement;
  if (!parent || !CJK.test(node.data) || parent.closest(SKIP_TREE) || parent.closest(SKIP_TEXT)) return;
  const next = t(node.data);
  if (next !== node.data) node.data = next;
}

function translateAttr(el, name) {
  const value = el.getAttribute(name);
  if (!value || !CJK.test(value) || el.closest("[data-no-i18n]")) return;
  const next = t(value);
  if (next !== value) el.setAttribute(name, next);
}

function translateTree(root) {
  if (root.nodeType === Node.TEXT_NODE) return translateText(root);
  if (root.nodeType !== Node.ELEMENT_NODE || root.closest(SKIP_TREE)) return;
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT, {
    acceptNode: (node) => node.nodeType === Node.ELEMENT_NODE && node.matches(SKIP_TREE) ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_ACCEPT,
  });
  for (let node = root; node; node = walker.nextNode()) {
    if (node.nodeType === Node.TEXT_NODE) translateText(node);
    else for (const name of ATTRS) if (node.hasAttribute(name)) translateAttr(node, name);
  }
}

if (dict) {
  document.documentElement.lang = "en";
  translateTree(document.body);
  new MutationObserver((records) => {
    for (const record of records) {
      if (record.type === "childList") record.addedNodes.forEach(translateTree);
      else if (record.type === "characterData") translateText(record.target);
      else translateAttr(record.target, record.attributeName);
    }
  }).observe(document.body, { subtree: true, childList: true, characterData: true, attributes: true, attributeFilter: ATTRS });
}
