    #if targetEnvironment(simulator)
    private func checkListingFixtureUI(_ expected: String, in directory: URL, attempts: Int) {
        guard attempts > 0 else { return }
        let release = directory.appendingPathComponent("mychef-capture-shopping")
        let shopping = FileManager.default.fileExists(atPath: release.path)
        let retry = { [weak self] in
            DispatchQueue.main.asyncAfter(deadline: .now() + 1) {
                self?.checkListingFixtureUI(expected, in: directory, attempts: attempts - 1)
            }
        }
        guard let webView, let window = webView.window, window.isKeyWindow,
              UIApplication.shared.applicationState == .active, !webView.isHidden,
              webView.alpha > 0, !webView.bounds.isEmpty else {
            try? Data("view-pending".utf8).write(
                to: directory.appendingPathComponent("mychef-listing-ui-status"), options: .atomic
            )
            retry()
            return
        }
        webView.evaluateJavaScript("""
            (() => {
              if (document.visibilityState !== 'visible') return 'view-pending';
              const [week, meal] = \(expected);
              if (document.querySelector('#sign-in-email')) return 'signed-out';
              const buttons = [...document.querySelectorAll('nav button')];
              const meals = buttons.find(button => button.textContent.trim() === 'Meals');
              const tab = buttons.find(button => button.textContent.trim() === 'Shopping list');
              if (!meals || !tab) return 'navigation-missing';
              const selectedWeek = new URLSearchParams(location.search).get('week');
              if (\(shopping)) {
                if (tab.getAttribute('aria-current') !== 'page') {
                  tab.click();
                  return 'shopping-pending';
                }
                const heading = [...document.querySelectorAll('h2')].find(
                  node => node.textContent.trim() === 'Shopping list.');
                const box = heading?.getBoundingClientRect();
                const ready = selectedWeek === week && box && box.width > 0 && box.height > 0 &&
                  box.right > 0 && box.bottom > 0 && box.left < innerWidth && box.top < innerHeight &&
                  document.body.innerText.includes('Cherry tomatoes') &&
                  document.body.innerText.includes('Rolled oats');
                const state = document.documentElement.dataset;
                if (!ready) {
                  delete state.mychefListingShoppingPaint;
                  delete state.mychefListingShoppingPaintRequested;
                  return 'shopping-pending';
                }
                if (state.mychefListingShoppingPaint === week) return 'ready';
                if (state.mychefListingShoppingPaintRequested !== week) {
                  state.mychefListingShoppingPaintRequested = week;
                  requestAnimationFrame(() => requestAnimationFrame(() => {
                    if (state.mychefListingShoppingPaintRequested === week) {
                      state.mychefListingShoppingPaint = week;
                    }
                  }));
                }
                return 'paint-pending';
              }
              if (selectedWeek !== week || meals.getAttribute('aria-current') !== 'page') {
                const state = document.documentElement.dataset;
                if (!state.mychefListingMealsOpened) {
                  state.mychefListingMealsOpened = 'true';
                  meals.click();
                }
                return 'week-pending';
              }
              const ready = [...document.querySelectorAll('.recipe-card h3')].some(title => title.textContent === meal);
              return ready ? 'ready' : 'meal-pending';
            })();
            """) { result, _ in
            if let state = result as? String {
                try? Data(state.utf8).write(to: directory.appendingPathComponent("mychef-listing-ui-status"), options: .atomic)
            }
            if result as? String == "ready" {
                let name = shopping ? "mychef-shopping-ready" : "mychef-meals-ready"
                try? Data("ready".utf8).write(to: directory.appendingPathComponent(name), options: .atomic)
                if shopping { return }
            }
            retry()
        }
    }
    #endif
    #if targetEnvironment(simulator)
    private func verifyListingNetworkFence() -> Bool {
        guard ListingCaptureNetwork.active,
              let local = URL(string: "https://localhost:8977/api/native/v1/session"),
              let publicImage = URL(string: "https://res.cloudinary.com/listing-fixture/image/upload/synthetic.png"),
              let publicAPI = URL(string: "https://mychef.dev/api/native/app/v1/profile"),
              let wrongPort = URL(string: "https://localhost:8980/api/native/v1/session"),
              ListingCaptureNetwork.permits(local),
              !ListingCaptureNetwork.permits(publicImage),
              !ListingCaptureNetwork.permits(publicAPI),
              !ListingCaptureNetwork.permits(wrongPort) else { return false }
        do {
            let marker = FileManager.default.temporaryDirectory.appendingPathComponent("mychef-listing-network-verified")
            try Data("loopback-only".utf8).write(to: marker, options: .atomic)
            return true
        } catch { return false }
    }
    #endif
