# Region layer sources

The files in this folder are the boundaries behind the Repeater Scopes tool (`#/tools/region-def`).

| File | Contents | Source |
|---|---|---|
| `states.geojson` | Oklahoma (`us-ok`). Also drawn as `us` and `us-south`: see below | geoBoundaries gbOpen USA ADM1 (`USA-ADM1-70603926`), from the United States Census Bureau cartographic boundary files, 2018. Public domain |
| `tul.geojson`, `okc.geojson`, `swo.geojson`, `mko.geojson`, `mlc.geojson`, `adm.geojson`, `law.geojson`, `csm.geojson`, `end.geojson` | The nine regions under `us-ok`, each a set of counties merged into one outline. The county lists are in `scripts/region-layers.yaml` and in `docs/region-def.md` | geoBoundaries gbOpen USA ADM2 (`USA-ADM2-52423323`), from the Census Bureau MAF/TIGER database, 2018. Public domain |

Retrieved 2026-12-04 (states) and 2026-12-07 (regions) through the geoBoundaries API (`https://www.geoboundaries.org/api/current/gbOpen/USA/`).
`tul` and `okc` are the OMB metropolitan statistical areas plus Washington and Pottawatomie counties.
The other seven regions are a proposal, so that every county in the state belongs to one region.

`us` and `us-south` cover more than Oklahoma, but this tool only answers for places inside Oklahoma,
so both use the Oklahoma outline. `layers.json` is written by hand for that reason.

## Rebuilding

The GeoJSON files were made with [region-import-tool](https://github.com/OKI-Mesh/region-import-tool)
(commit `a434b59`, with the two stray lines after `get_layer` in `main.py` removed) from `scripts/region-layers.yaml`:

```
uv run region-import-tool scripts/region-layers.yaml --out-dir out
```

Copy `states.geojson` and the nine region files from `out/` into this folder. Do not copy the
generated `layers.json` or `us-south.geojson`. Then run `node scripts/check-region-data.js --strict`
and update `known-points.json` if a boundary moved.

## Attribution

Runfola, D. et al. (2020) geoBoundaries: A global database of political administrative boundaries.
PLoS ONE 15(4): e0231866. https://doi.org/10.1371/journal.pone.0231866
