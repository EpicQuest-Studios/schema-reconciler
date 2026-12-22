#!/usr/bin/env node
// Sets the version of all three languages: set-version.mjs <x.y.z>
import { globSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const root = join(import.meta.dirname, "../..");
const next = process.argv[2] ?? "";
if (!/^\d+\.\d+\.\d+$/.test(next)) {
    console.error("usage: set-version.mjs <x.y.z>");
    process.exit(2);
}
const read = (f) => readFileSync(join(root, f), "utf8");
const old = /<version>(\d+\.\d+\.\d+)</.exec(read("java/pom.xml"))[1];
const oldText = new RegExp(`(?<![\\d.])${old.replaceAll(".", "\\.")}(?![\\d.]*\\d)`, "g");

function edit(file, change) {
    const before = read(file);
    const after = change(before);
    if (after === before && next !== old) throw new Error(`${file}: ${old} not found`);
    writeFileSync(join(root, file), after);
}

// The first <version> is the project's own, or its parent's.
for (const f of ["java/pom.xml", ...globSync("java/*/pom.xml", { cwd: root })]) {
    edit(f, (s) => s.replace(`<version>${old}</version>`, `<version>${next}</version>`));
}

// Line by line, to keep the layout. A package's own version comes first.
for (const f of ["typescript/package.json", ...globSync("typescript/packages/*/package.json", { cwd: root })]) {
    edit(f, (s) => s.replace(`"version": "${old}"`, `"version": "${next}"`)
        .replace(/("@epicquest-studios\/[^"]+": )"[^"]+"/g, `$1"${next}"`));
}

// Third-party packages may have the same version, so edit this one by entry.
edit("typescript/package-lock.json", (s) => {
    const lock = JSON.parse(s);
    const print = () => JSON.stringify(lock, null, 4) + "\n";
    if (print() !== s) throw new Error("package-lock.json: not in the format npm writes");
    lock.version = next;
    for (const [path, p] of Object.entries(lock.packages)) {
        if (path !== "" && !/^packages\/[^/]+$/.test(path)) continue;
        p.version = next;
        for (const deps of [p.dependencies, p.devDependencies, p.peerDependencies]) {
            for (const name of Object.keys(deps ?? {})) {
                if (name.startsWith("@epicquest-studios/")) deps[name] = next;
            }
        }
    }
    return print();
});

for (const lang of ["java", "typescript", "go"]) {
    edit(`${lang}/BINDING.md`, (s) => s.replace(/^\| Implementation version \|.*$/m,
        (line) => line.replace(oldText, next)));
    edit(`${lang}/README.md`, (s) => s.replace(oldText, next)); // install commands
}
const minor = (v) => v.split(".").slice(0, 2).join(".");
if (minor(next) !== minor(old)) { // the specification has the same one
    for (const lang of ["java", "typescript", "go"]) {
        edit(`${lang}/BINDING.md`, (s) => s.replace(`| Specification version | ${minor(old)} |`,
            `| Specification version | ${minor(next)} |`));
    }
    edit("SPEC.md", (s) => s.replace(`| **Version** | ${minor(old)},`, `| **Version** | ${minor(next)},`));
}
console.log(`${old} -> ${next}`);
