package httpapi

const sharedPageCSS = `
    :root { color-scheme: dark; --bg: #090d14; --panel: #111927; --panel2: #151f30; --text: #ecf3ff; --muted: #9fb0c7; --line: #263750; --accent: #71d6ff; --accent2: #a7f3b8; --warn: #ffd479; }
    * { box-sizing: border-box; }
    body { margin: 0; font-family: ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; background: radial-gradient(circle at 20% 0%, #13253e 0, var(--bg) 36rem); color: var(--text); line-height: 1.55; }
    a { color: var(--accent); text-decoration: none; }
    a:hover { text-decoration: underline; }
    code { color: var(--accent2); background: #0a111d; border: 1px solid var(--line); border-radius: .35rem; padding: .08rem .32rem; overflow-wrap: anywhere; }
    header, main, footer { width: min(1120px, calc(100% - 2rem)); margin: 0 auto; }
    header { padding: 4rem 0 2rem; }
    main { display: grid; gap: 1rem; padding-bottom: 3rem; }
    footer { color: var(--muted); padding: 0 0 2.5rem; font-size: .92rem; }
    h1 { margin: .25rem 0 .75rem; font-size: clamp(2.1rem, 6vw, 4.6rem); line-height: 1; letter-spacing: -.045em; }
    h2 { margin: 0 0 .8rem; font-size: 1.25rem; }
    p { margin: .4rem 0 .8rem; }
    .eyebrow { color: var(--accent); font-weight: 700; text-transform: uppercase; letter-spacing: .12em; font-size: .8rem; }
    .lede { color: var(--muted); max-width: 760px; font-size: 1.12rem; }
    .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(280px, 1fr)); gap: 1rem; }
    section, .card { background: color-mix(in srgb, var(--panel) 88%, transparent); border: 1px solid var(--line); border-radius: 1rem; padding: 1.25rem; box-shadow: 0 18px 50px rgb(0 0 0 / .18); }
    .actions { display: flex; flex-wrap: wrap; gap: .7rem; margin-top: 1.4rem; }
    .button { border: 1px solid #3b5578; background: var(--panel2); color: var(--text); border-radius: .65rem; padding: .65rem .9rem; font-weight: 650; }
    .button.primary { background: #123d58; border-color: #28749f; }
    .pill { display: inline-flex; align-items: center; border: 1px solid var(--line); border-radius: 999px; color: var(--accent2); padding: .18rem .58rem; margin: .1rem .2rem .1rem 0; background: #0b1421; font-size: .88rem; }
    dl { display: grid; grid-template-columns: max-content 1fr; gap: .55rem .9rem; margin: 0; }
    dt { color: var(--muted); font-weight: 650; }
    dd { margin: 0; overflow-wrap: anywhere; }
    ul { margin: .5rem 0 0; padding-left: 1.2rem; }
    li { margin: .48rem 0; }
    table { width: 100%; border-collapse: collapse; font-size: .93rem; }
    th, td { text-align: left; vertical-align: top; padding: .55rem .5rem; border-bottom: 1px solid var(--line); }
    th { color: var(--muted); font-size: .8rem; text-transform: uppercase; letter-spacing: .06em; }
    td:first-child { white-space: nowrap; }
    .muted { color: var(--muted); }
    .warning { color: var(--warn); }
    @media (max-width: 680px) { header { padding-top: 2.5rem; } dl { grid-template-columns: 1fr; } table { display: block; overflow-x: auto; } }
`
