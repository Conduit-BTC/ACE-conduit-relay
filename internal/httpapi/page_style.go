package httpapi

const sharedPageCSS = `
    :root {
      color-scheme: dark;
      --bg: #05001d;
      --surface: #100b27;
      --surface-2: #160c33;
      --surface-hover: #211736;
      --text: #fafafa;
      --muted: #c1bdcd;
      --lede: #e7e0ef;
      --line: rgb(255 255 255 / 12%);
      --primary: #bb00ff;
      --primary-hover: #a600e3;
      --accent: #d77aff;
      --accent-soft: #e3b8ff;
      --orange: #f7771b;
      --pink: #d32973;
      --violet: #5521c3;
      --radius: 1rem;
      --shadow: 0 16px 32px rgb(0 0 0 / 18%);
      --font-display: "Poppins", ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
      --font-body: "Poppins", ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
      --font-mono: ui-monospace, "SFMono-Regular", Consolas, monospace;
    }
    * { box-sizing: border-box; }
    html { scroll-behavior: smooth; }
    body {
      margin: 0;
      min-height: 100vh;
      font-family: var(--font-body);
      font-size: 16px;
      line-height: 1.625;
      color: var(--text);
      background-color: var(--bg);
      background-image:
        radial-gradient(ellipse 75% 48% at 50% -14%, rgb(187 0 255 / 18%), transparent 68%),
        radial-gradient(ellipse 55% 36% at 88% 0%, rgb(85 33 195 / 18%), transparent 70%),
        radial-gradient(circle at 1px 1px, rgb(255 255 255 / 5%) 1px, transparent 1.5px),
        linear-gradient(135deg, rgb(187 0 255 / 7%) 0%, transparent 32%, rgb(85 33 195 / 10%) 78%, transparent 100%);
      background-size: auto, auto, 28px 28px, auto;
      background-repeat: no-repeat, no-repeat, repeat, no-repeat;
    }
    ::selection { background: rgb(187 0 255 / 38%); color: #fff; }
    a { color: var(--accent); text-decoration: none; text-underline-offset: 4px; }
    a:hover { color: var(--accent-soft); text-decoration: underline; }
    :focus-visible { outline: 2px solid var(--accent-soft); outline-offset: 4px; }
    code { font-family: var(--font-mono); color: var(--accent-soft); background: rgb(187 0 255 / 12%); border: 1px solid rgb(187 0 255 / 22%); border-radius: .35rem; padding: .08rem .32rem; overflow-wrap: anywhere; }
    header, main, footer { width: min(1120px, calc(100% - 2rem)); margin: 0 auto; }
    .topbar { position: sticky; top: 0; z-index: 10; background: rgb(5 0 29 / 72%); backdrop-filter: blur(14px); -webkit-backdrop-filter: blur(14px); border-bottom: 1px solid var(--line); }
    .topbar-inner { width: min(1120px, calc(100% - 2rem)); margin: 0 auto; height: 4rem; display: flex; align-items: center; justify-content: space-between; gap: 1rem; }
    .brand { display: inline-flex; align-items: center; gap: .8rem; color: var(--text); }
    .brand:hover { text-decoration: none; color: var(--text); }
    .brand img { display: block; height: 28px; width: auto; }
    .brand-divider { width: 1px; height: 1.4rem; background: rgb(255 255 255 / 20%); }
    .brand-label { color: var(--muted); font-size: .78rem; font-weight: 600; letter-spacing: .14em; text-transform: uppercase; }
    .topnav { display: flex; align-items: center; gap: .25rem; }
    .topnav a { color: var(--muted); font-size: .9rem; font-weight: 500; padding: .4rem .75rem; border-radius: .5rem; }
    .topnav a:hover, .topnav a[aria-current="page"] { color: var(--text); background: rgb(255 255 255 / 6%); text-decoration: none; }
    header.hero { display: grid; grid-template-columns: minmax(0, 1.1fr) minmax(0, .9fr); gap: 3rem; align-items: center; padding: 4.5rem 0 3rem; }
    .hero-copy { min-width: 0; }
    .hero-card { position: relative; min-width: 0; padding: 1.4rem; border: 1px solid rgb(187 0 255 / 32%); border-radius: var(--radius); background: linear-gradient(160deg, rgb(187 0 255 / 14%), rgb(16 11 39 / 94%) 45%, rgb(85 33 195 / 16%)); box-shadow: 0 24px 64px rgb(187 0 255 / 14%), var(--shadow); }
    .hero-card::before { content: ""; position: absolute; inset: -1px; border-radius: inherit; padding: 1px; background: linear-gradient(135deg, rgb(187 0 255 / 70%), transparent 40%, transparent 65%, rgb(247 119 27 / 45%)); -webkit-mask: linear-gradient(#000 0 0) content-box, linear-gradient(#000 0 0); -webkit-mask-composite: xor; mask-composite: exclude; pointer-events: none; }
    .hero-card-head { display: flex; align-items: center; justify-content: space-between; gap: 1rem; margin-bottom: 1rem; }
    .hero-card h2 { margin: 0; font-size: 1.15rem; letter-spacing: 0; }
    .hero-card dl { grid-template-columns: 6.5rem minmax(0, 1fr); gap: .6rem .9rem; font-size: .9rem; }
    .status { display: inline-flex; align-items: center; gap: .45rem; color: var(--muted); font-size: .8rem; font-weight: 500; }
    .status-dot { width: .5rem; height: .5rem; border-radius: 50%; background: #3ddc84; box-shadow: 0 0 0 4px rgb(61 220 132 / 16%); }
    .snippet { margin: 1.1rem 0 0; padding: .75rem .9rem; overflow-x: auto; white-space: pre-wrap; overflow-wrap: anywhere; font-family: var(--font-mono); font-size: .82rem; color: var(--accent-soft); background: rgb(5 0 29 / 80%); border: 1px solid var(--line); border-radius: .6rem; }
    .snippet code { border: 0; background: transparent; padding: 0; color: inherit; }
    .snippet code::before { content: "$ "; color: var(--muted); }
    .small { font-size: .82rem; margin-bottom: 0; }
    main { display: grid; gap: 1.25rem; padding-bottom: 3rem; }
    footer { color: var(--muted); border-top: 1px solid var(--line); padding: 1.5rem 0 2.5rem; font-size: .92rem; }
    h1, h2, h3, h4 { font-family: var(--font-display); font-weight: 600; line-height: 1.2; text-wrap: balance; }
    h1 { margin: .25rem 0 .75rem; font-size: clamp(2.4rem, 5vw, 4.25rem); letter-spacing: -.04em; }
    h2 { margin: 0 0 .8rem; font-size: clamp(1.5rem, 2.4vw, 2rem); letter-spacing: -.02em; }
    h3 { margin: 1.1rem 0 .45rem; }
    h4 { margin: .9rem 0 .35rem; color: var(--muted); font-size: .86rem; text-transform: uppercase; letter-spacing: .06em; }
    p { margin: .4rem 0 .8rem; text-wrap: pretty; }
    .eyebrow { color: var(--accent-soft); font-weight: 600; text-transform: uppercase; letter-spacing: .12em; font-size: .8rem; }
    .lede { color: var(--lede); max-width: 760px; font-size: 1.12rem; }
    .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(280px, 1fr)); gap: 1rem; }
    section, .card { background: color-mix(in srgb, var(--surface) 92%, transparent); border: 1px solid var(--line); border-radius: var(--radius); padding: 1.35rem; box-shadow: var(--shadow); }
    .actions { display: flex; flex-wrap: wrap; gap: .7rem; margin-top: 1.4rem; }
    .button { display: inline-flex; align-items: center; justify-content: center; gap: .45rem; min-height: 2.5rem; border: 1px solid #ffffff47; background: var(--surface-2); color: var(--text); border-radius: .5rem; padding: .65rem .9rem; font-weight: 600; font-size: .9rem; transition: background-color .16s ease-out, border-color .16s ease-out, color .16s ease-out, box-shadow .16s ease-out; }
    .button:hover { background: var(--surface-hover); border-color: #ffffff7a; color: var(--text); text-decoration: none; }
    .button:active { box-shadow: inset 0 2px 5px rgb(5 0 29 / 24%); }
    .button.primary { background: var(--primary); border-color: var(--primary); color: var(--text); }
    .button.primary:hover { background: var(--primary-hover); border-color: var(--primary-hover); color: var(--text); }
    .pill { display: inline-flex; align-items: center; border: 1px solid rgb(187 0 255 / 45%); border-radius: 999px; color: var(--accent-soft); padding: .18rem .58rem; margin: .1rem .2rem .1rem 0; background: rgb(187 0 255 / 12%); font-size: .88rem; }
    dl { display: grid; grid-template-columns: max-content 1fr; gap: .55rem .9rem; margin: 0; }
    dt { color: var(--muted); font-weight: 600; }
    dd { margin: 0; overflow-wrap: anywhere; }
    ul { margin: .5rem 0 0; padding-left: 1.2rem; }
    li { margin: .48rem 0; }
    table { width: 100%; border-collapse: collapse; font-size: .93rem; }
    th, td { text-align: left; vertical-align: top; padding: .55rem .5rem; border-bottom: 1px solid var(--line); }
    th { color: var(--muted); font-size: .8rem; text-transform: uppercase; letter-spacing: .06em; }
    td:first-child { white-space: nowrap; }
    .muted { color: var(--muted); }
    .warning { color: var(--orange); }
    @media (max-width: 900px) { header.hero { grid-template-columns: 1fr; gap: 2rem; padding-top: 3rem; } }
    @media (max-width: 680px) { dl, .hero-card dl { grid-template-columns: 1fr; gap: .2rem; } dd { margin-bottom: .5rem; } table { display: block; overflow-x: auto; } .brand-divider, .brand-label { display: none; } .topnav a { padding: .4rem .55rem; } }
`
