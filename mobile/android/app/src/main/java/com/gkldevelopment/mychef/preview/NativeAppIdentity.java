package com.gkldevelopment.mychef.preview;

import java.net.URI;
import java.util.Map;

/** Uses actual package identity; a client declaration alone grants nothing. */
public final class NativeAppIdentity {
    private static final String PUBLIC_LANE = "public-app";
    private static final String PUBLIC_ORIGIN = "https://mychef.dev";
    private static final String POLICY_PATH = "/api/native/v1/identity-status";

    private NativeAppIdentity() {}

    public static boolean isPublic(String lane) {
        return PUBLIC_LANE.equals(lane);
    }
    public static String packageFor(String lane) {
        if ("preview".equals(lane)) return "com.gkldevelopment.mychef.preview";
        if ("app".equals(lane) || isPublic(lane)) return "dev.mychef.app";
        throw new IllegalArgumentException("Unsupported native identity");
    }
    public static void require(String installedPackage, String lane) {
        if (!packageFor(lane).equals(installedPackage)) {
            throw new IllegalArgumentException("Native package differs from its prepared identity");
        }
    }
    public static URI apiOrigin(String installedPackage, String lane, String value) {
        require(installedPackage, lane);
        if (!isPublic(lane)) return NativeBoundary.origin(value);
        if (!PUBLIC_ORIGIN.equals(value)) throw new IllegalArgumentException("Invalid public API origin");
        return URI.create(PUBLIC_ORIGIN);
    }

    // Public account traffic requires the separate lane-bound storage and login flow.
    public static void requirePublicProbe(String lane, String method, String path, Map<String, String> headers, String body) {
        if (isPublic(lane) && (!"GET".equals(method) || !POLICY_PATH.equals(path) || !body.isEmpty()
                || !(headers.isEmpty() || (headers.size() == 1 && headers.containsKey("accept"))))) {
            throw new IllegalArgumentException("Public app requests are limited to the anonymous policy probe");
        }
    }

    public static final String ORDINARY_PREFIX = "/api/native/v1/ordinary/";
    public static final String SUBSCRIBER_PREFIX = "/api/native/v1/subscription/";

    public static String publicSubscriberStatusPath(String lane, String method, String logicalPath) {
        if (!isPublic(lane) || !"POST".equals(method) || !(SUBSCRIBER_PREFIX + "status").equals(logicalPath))
            throw new IllegalArgumentException("Invalid public subscriber status route");
        return "/api/native/app/v1/subscription/status";
    }

    public static String publicOrdinaryPath(String lane, String method, String logicalPath) {
        if (!isPublic(lane) || !logicalPath.startsWith(ORDINARY_PREFIX))
            throw new IllegalArgumentException("Invalid ordinary app lane");
        String route = logicalPath.substring(ORDINARY_PREFIX.length());
        String[] parts = route.split("\\?", 2);
        String suffix = parts[0];
        boolean allowed;
        switch (suffix) {
            case "session":
                allowed = "GET".equals(method) || "POST".equals(method);
                break;
            case "profile": case "planning-reminders":
                allowed = "GET".equals(method) || "PUT".equals(method);
                break;
            case "planning-reminders/installation":
                allowed = "PUT".equals(method) || "DELETE".equals(method);
                break;
            case "menus": case "billing/play/offers":
                allowed = "GET".equals(method);
                break;
            case "email/verification/resend": case "email/verification/confirm":
                allowed = "POST".equals(method);
                break;
            case "login": case "refresh": case "logout": case "account/deletion": case "planning-reminders/open":
                allowed = "POST".equals(method);
                break;
            default:
                boolean detail = suffix.matches("(?:menus|recipes)/[1-9][0-9]{0,18}");
                boolean shopping = suffix.matches("shopping/[0-9]{4}-[0-9]{2}-[0-9]{2}");
                boolean plannerRecord = suffix.matches("planner-permissions/[a-f0-9]{32}");
                boolean plannerAction = suffix.matches("planner-permissions/[a-f0-9]{32}/(?:prepare|allow)");
                allowed = ("GET".equals(method) && (detail || shopping || plannerRecord))
                    || ("PUT".equals(method) && shopping)
                    || ("DELETE".equals(method) && plannerRecord)
                    || ("POST".equals(method) && plannerAction);
        }
        if (!allowed || (parts.length == 2 && !"menus".equals(suffix)))
            throw new IllegalArgumentException("Invalid ordinary app route");
        return "/api/native/app/v1/" + route;
    }

    public static String apiPath(String lane, String logicalPath) {
        packageFor(lane);
        String prefix = "/api/native/v1/";
        if (!logicalPath.startsWith(prefix)) throw new IllegalArgumentException("Unsupported native API path");
        return !"preview".equals(lane) ? "/api/native/app/v1/" + logicalPath.substring(prefix.length()) : logicalPath;
    }
    public static boolean appOpeningLink(String lane, String value) {
        return ("app".equals(lane) || isPublic(lane)) && (PUBLIC_ORIGIN + "/app/open").equals(value);
    }
}
