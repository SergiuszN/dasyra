// The page as text for a model: what a person sees, with everything that can be used marked by a number.
// Numbers stay with their elements until the page changes.
(() => {
	const ids = window.__ids ??= new Map(), els = window.__els ??= []
	const skip = new Set(["SCRIPT", "STYLE", "NOSCRIPT", "TEMPLATE", "SVG", "HEAD", "IFRAME", "VIDEO", "AUDIO", "CANVAS", "OPTION"])
	const usable = `a[href],button,input,select,textarea,summary,[contenteditable=""],[contenteditable=true],
		[role=button],[role=link],[role=checkbox],[role=radio],[role=tab],[role=option],[role=menuitem],[role=combobox],[role=switch]`
	const clean = s => (s || "").replace(/\s+/g, " ").trim()
	const out = []

	const number = el => {
		if (!ids.has(el)) { ids.set(el, els.length); els.push(el) }
		return ids.get(el)
	}
	const named = id => clean((id || "").split(" ").map(i => i && document.getElementById(i)?.innerText).join(" "))
	const label = el => clean(el.getAttribute("aria-label") || named(el.getAttribute("aria-labelledby")) || el.labels?.[0]?.innerText ||
		el.placeholder || el.title || el.querySelector?.("img[alt]")?.alt || el.name).slice(0, 100)
	const address = a => {
		const url = new URL(a.href, location.href)
		if (!url.protocol.startsWith("http")) return ""
		const path = url.pathname + url.search
		if (url.hash && url.pathname === location.pathname) return " " + url.hash.slice(0, 60)
		return " " + (url.host === location.host ? "" : url.origin) + (path.length > 150 ? url.pathname : path)
	}
	// A short text goes inside the brackets: on its own line it is unclear which number it belongs to
	const compact = el => !el.querySelector(usable) && clean(el.innerText).length <= 120
	const caption = el => compact(el) ? ` "${clean(el.innerText) || label(el)}"` : ""
	const describe = el => {
		const n = number(el), tag = el.tagName, off = el.disabled ? " disabled" : ""
		if (tag === "SELECT") {
			const options = [...el.options].map(o => clean(o.text)), more = options.length - 40
			return `[${n} select "${label(el)}" = "${clean(el.selectedOptions[0]?.text)}" of: ${options.slice(0, 40).join(" | ")}${more > 0 ? ` | …${more} more` : ""}${off}]`
		}
		if (tag === "TEXTAREA" || tag === "INPUT" && !["checkbox", "radio", "button", "submit", "reset", "image"].includes(el.type)) {
			return `[${n} field "${label(el)}" = "${el.type === "password" ? "" : clean(el.value).slice(0, 100)}"${off}]`
		}
		if (tag === "INPUT" && (el.type === "checkbox" || el.type === "radio")) return `[${n} ${el.type} "${label(el)}" ${el.checked ? "on" : "off"}${off}]`
		if (tag === "INPUT") return `[${n} button "${clean(el.value) || label(el)}"${off}]`
		const state = ["aria-checked", "aria-selected", "aria-expanded"].filter(a => el.hasAttribute(a)).map(a => ` ${a.slice(5)}=${el.getAttribute(a)}`).join("")
		const kind = tag === "A" ? "link" + address(el) : el.getAttribute("role") || "button"
		return `[${n} ${kind}${caption(el)}${state}${off}]`
	}

	const walk = (node, inPointer) => {
		if (node.nodeType === Node.TEXT_NODE) {
			if (node.data.trim() && getComputedStyle(node.parentElement || node.getRootNode().host).visibility === "visible") out.push(node.data.replace(/\s+/g, " "))
			return
		}
		if (node.nodeType !== Node.ELEMENT_NODE || skip.has(node.tagName.toUpperCase())) return
		const style = getComputedStyle(node)
		if (style.display === "none" || node.type === "hidden") return
		const block = !style.display.startsWith("inline") && style.display !== "contents"
		if (block) out.push("\n")

		// A styled div that reacts to clicks shows it only by the cursor
		const pointer = style.cursor === "pointer"
		const isUsable = node.matches(usable) || pointer && !inPointer && !node.querySelector(usable) && node.tagName !== "LABEL"
		if (isUsable) out.push(" " + describe(node) + " ")
		if (isUsable && compact(node)) {
			if (block) out.push("\n")
			return
		}
		const before = out.length
		if (!["SELECT", "TEXTAREA"].includes(node.tagName)) {
			for (const child of (node.shadowRoot || node).childNodes) walk(child, pointer)
		}
		if (isUsable && !["INPUT", "SELECT", "TEXTAREA"].includes(node.tagName) && !out.slice(before).join("").trim()) out.push(label(node))
		if (node.tagName === "BR" || block) out.push("\n")
		if (node.tagName === "TD" || node.tagName === "TH") out.push(" | ")
	}
	if (document.body) walk(document.body, false)
	const text = out.join("").split("\n").map(clean).filter(Boolean).join("\n")
	return {url: location.href, title: document.title, text, loading: document.readyState === "loading"}
})()
