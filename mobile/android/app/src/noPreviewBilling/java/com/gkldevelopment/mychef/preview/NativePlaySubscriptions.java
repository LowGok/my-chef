package com.gkldevelopment.mychef.preview;

import android.app.Activity;
import android.content.Context;
import com.getcapacitor.JSArray;
import com.getcapacitor.JSObject;
import java.util.function.Consumer;
import org.json.JSONObject;

final class NativePlaySubscriptions {
    NativePlaySubscriptions(Context context) {}
    void quotes(JSArray input, Consumer<JSObject> respond) { respond.accept(null); }
    void purchase(Activity activity, JSONObject input, Consumer<JSObject> respond) { respond.accept(null); }
    void receipts(boolean unfinished, Consumer<JSObject> respond) { respond.accept(null); }
    void finish(String id, Consumer<JSObject> respond) { respond.accept(null); }
    void close() {}
}
