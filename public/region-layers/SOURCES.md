# Region layer sources

The files in this folder are the boundaries behind the Repeater Scopes tool (`#/tools/region-def`).

| File | Contents | Source |
|---|---|---|
| `states.geojson` | Oklahoma (`us-ok`). Also drawn as `us` and `us-south`: see below | geoBoundaries gbOpen USA ADM1 (`USA-ADM1-70603926`), from the United States Census Bureau cartographic boundary files, 2018. Public domain |
| `tul.geojson` | Tulsa metro (`tul`): Tulsa, Creek, Okmulgee, Osage, Pawnee, Rogers and Wagoner counties, merged | geoBoundaries gbOpen USA ADM2 (`USA-ADM2-52423323`), from the Census Bureau MAF/TIGER database, 2018. Public domain |
| `okc.geojson` | Oklahoma City metro (`okc`): Oklahoma, Canadian, Cleveland, Grady, Lincoln, Logan and McClain counties, merged | Same as `tul.geojson` |

Retrieved 2026-12-04 through the geoBoundaries API (`https://www.geoboundaries.org/api/current/gbOpen/USA/`).
The metro county lists are the OMB metropolitan statistical areas.

`us` and `us-south` cover more than Oklahoma, but this tool only answers for places inside Oklahoma,
so both use the Oklahoma outline. `layers.json` is written by hand for that reason.

## Rebuilding

The GeoJSON files were made with [region-import-tool](https://github.com/OKI-Mesh/region-import-tool)
(commit `a434b59`) from `scripts/region-layers.yaml`:

```
uv run region-import-tool scripts/region-layers.yaml --out-dir out
```

Copy `states.geojson`, `tul.geojson` and `okc.geojson` from `out/` into this folder. Do not copy the
generated `layers.json` or `us-south.geojson`. Then run `node scripts/check-region-data.js --strict`
and update `known-points.json` if a boundary moved.

## Attribution

Runfola, D. et al. (2020) geoBoundaries: A global database of political administrative boundaries.
PLoS ONE 15(4): e0231866. https://doi.org/10.1371/journal.pone.0231866
