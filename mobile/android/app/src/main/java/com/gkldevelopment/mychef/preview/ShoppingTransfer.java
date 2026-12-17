package com.gkldevelopment.mychef.preview;

import java.nio.charset.StandardCharsets;
import java.util.HashMap;
import java.util.HashSet;
import java.util.Iterator;
import java.util.Map;
import java.util.Set;
import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

final class ShoppingTransfer {
    private static final String LIST_PREFIX = "mychef.shopping.list.";
    private static final int MAX_BYTES = 8 * 1024 * 1024;

    private ShoppingTransfer() {}

    static String canonicalSnapshot(String raw) throws JSONException {
        if (raw.getBytes(StandardCharsets.UTF_8).length > MAX_BYTES)
            throw new JSONException("Shopping snapshot too large");
        JSONObject snapshot = new JSONObject(raw);
        JSONObject entries = snapshot.getJSONObject("entries");
        for (Iterator<String> names = entries.keys(); names.hasNext();) {
            String name = names.next();
            if (!(entries.opt(name) instanceof String value)) throw new JSONException("Invalid shopping entry");
            if ("mychef.shopping.suspended".equals(name)) {
                if (!"1".equals(value)) throw new JSONException("Invalid shopping suspension");
            } else {
                entries.put(name, new JSONObject(value).toString(0));
            }
        }
        return snapshot.toString(0);
    }

    static boolean containsPending(String source, String destination, String owner, String instance) throws JSONException {
        if (source.getBytes(StandardCharsets.UTF_8).length > MAX_BYTES ||
                destination.getBytes(StandardCharsets.UTF_8).length > MAX_BYTES) return false;
        Map<String, JSONArray> previous = pendingByWeek(entries(source, owner, instance), owner);
        Map<String, JSONArray> target = pendingByWeek(entries(destination, owner, instance), owner);
        Set<String> carried = new HashSet<>();
        for (Map.Entry<String, JSONArray> entry : previous.entrySet()) {
            JSONArray original = entry.getValue();
            if (original.length() == 0) continue;
            JSONArray pending = target.get(entry.getKey());
            if (pending == null) return false;
            int next = 0;
            for (int index = 0; index < pending.length(); index++) {
                JSONObject edit = pending.getJSONObject(index);
                String key = edit.getString("key");
                if (next == original.length()) continue;
                JSONObject expected = original.getJSONObject(next);
                if (!key.equals(expected.opt("key"))) continue;
                if (!carried.add(key) || !sameValue(expected.getJSONObject("edit"), edit.getJSONObject("edit"), 0) ||
                        !sameValue(expected.opt("before"), edit.opt("before"), 0)) return false;
                next++;
            }
            if (next != original.length()) return false;
        }
        return true;
    }

    static boolean retainsListData(String source, String current, String destination) throws JSONException {
        Map<String, JSONObject> trusted = listData(source, true);
        if (current != null) trusted.putAll(listData(current, false));
        Map<String, JSONObject> proposed = listData(destination, false);
        if (!proposed.keySet().equals(trusted.keySet())) return false;
        for (Map.Entry<String, JSONObject> list : trusted.entrySet()) {
            if (!sameValue(list.getValue(), proposed.get(list.getKey()), 0)) return false;
        }
        return true;
    }

    private static Map<String, JSONObject> listData(String snapshot, boolean pendingOnly) throws JSONException {
        JSONObject entries = new JSONObject(snapshot).getJSONObject("entries");
        Map<String, JSONObject> lists = new HashMap<>();
        for (Iterator<String> names = entries.keys(); names.hasNext();) {
            String name = names.next();
            if (!name.startsWith(LIST_PREFIX)) continue;
            JSONObject list = new JSONObject(entries.getString(name));
            if (pendingOnly && list.getJSONArray("queue").length() == 0) continue;
            list.remove("queue");
            lists.put(name, list);
        }
        return lists;
    }

    private static JSONObject entries(String raw, String owner, String instance) throws JSONException {
        JSONObject snapshot = new JSONObject(raw);
        if (!Integer.valueOf(1).equals(snapshot.get("version"))) throw new JSONException("Invalid shopping snapshot");
        JSONObject entries = snapshot.getJSONObject("entries");
        JSONObject cached = new JSONObject(entries.getString("mychef.shopping.owner"));
        JSONObject profile = cached.getJSONObject("profile");
        if (!owner.equals(profile.opt("id")) || !instance.equals(profile.opt("accountInstance")) ||
                !(cached.opt("week") instanceof String)) throw new JSONException("Invalid shopping owner");
        return entries;
    }

    private static Map<String, JSONArray> pendingByWeek(JSONObject entries, String owner) throws JSONException {
        Map<String, JSONArray> inbox = new HashMap<>();
        Set<String> keys = new HashSet<>();
        String prefix = LIST_PREFIX + owner + ".";
        for (Iterator<String> names = entries.keys(); names.hasNext();) {
            String name = names.next();
            if (!(entries.opt(name) instanceof String)) throw new JSONException("Invalid shopping entry");
            if ("mychef.shopping.owner".equals(name) || "mychef.shopping.suspended".equals(name)) continue;
            if (!name.startsWith(prefix)) throw new JSONException("Unexpected shopping entry");
            String week = name.substring(prefix.length());
            JSONObject list = new JSONObject(entries.getString(name));
            JSONObject base = list.getJSONObject("base");
            Object revision = base.opt("revision");
            if (!week.matches("[0-9]{4}-[0-9]{2}-[0-9]{2}") || !week.equals(base.opt("week")) ||
                    hasPrivateImports(list) || hasPrivateImports(base) ||
                    !(base.opt("items") instanceof JSONArray) || !(base.opt("meals") instanceof JSONArray) ||
                    !(base.opt("sourceVersion") instanceof String) ||
                    !(revision instanceof Number number) || number.doubleValue() != number.longValue() ||
                    number.longValue() < 0 || number.longValue() > 9007199254740991L)
                throw new JSONException("Invalid shopping week");
            JSONArray queue = list.getJSONArray("queue");
            for (int index = 0; index < queue.length(); index++) {
                if (!(queue.getJSONObject(index).opt("key") instanceof String key) || !keys.add(key))
                    throw new JSONException("Invalid or duplicate shopping edit key");
            }
            inbox.put(week, queue);
        }
        return inbox;
    }

    private static boolean hasPrivateImports(JSONObject value) {
        return value.has("privateImports") && !Boolean.FALSE.equals(value.opt("privateImports"));
    }

    private static boolean sameValue(Object expected, Object actual, int depth) throws JSONException {
        if (depth > 20) return false;
        if (expected instanceof JSONObject left && actual instanceof JSONObject right) {
            if (left.length() != right.length()) return false;
            for (Iterator<String> keys = left.keys(); keys.hasNext();) {
                String key = keys.next();
                if (!right.has(key) || !sameValue(left.get(key), right.get(key), depth + 1)) return false;
            }
            return true;
        }
        if (expected instanceof JSONArray left && actual instanceof JSONArray right) {
            if (left.length() != right.length()) return false;
            for (int index = 0; index < left.length(); index++) {
                if (!sameValue(left.get(index), right.get(index), depth + 1)) return false;
            }
            return true;
        }
        if (expected == null || actual == null || expected == JSONObject.NULL || actual == JSONObject.NULL)
            return expected == actual;
        return expected.equals(actual);
    }
}
