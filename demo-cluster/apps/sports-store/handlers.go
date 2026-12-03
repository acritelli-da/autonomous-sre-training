package main

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
)

const cartCookie = "cart_id"

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type App struct {
	store    *Store
	products productLister // catalog service, or store when there is none
	pages    map[string]*template.Template
}

func NewApp(store *Store, products productLister) (*App, error) {
	funcs := template.FuncMap{
		"money": func(cents int) string { return fmt.Sprintf("$%d.%02d", cents/100, cents%100) },
	}
	pages := map[string]*template.Template{}
	for _, name := range []string{"home", "checkout"} {
		t, err := template.New("").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		pages[name] = t
	}
	return &App{store: store, products: products, pages: pages}, nil
}

func (a *App) render(w http.ResponseWriter, status int, page string, data any) {
	var buf bytes.Buffer
	if err := a.pages[page].ExecuteTemplate(&buf, "layout", data); err != nil {
		slog.Error("render", "page", page, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

func serverError(w http.ResponseWriter, err error) {
	slog.Error("request failed", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// existingCartID returns the cart ID from the cookie if it refers to a real cart.
func (a *App) existingCartID(r *http.Request) string {
	c, err := r.Cookie(cartCookie)
	if err != nil || !uuidRe.MatchString(c.Value) {
		return ""
	}
	ok, err := a.store.CartExists(r.Context(), c.Value)
	if err != nil || !ok {
		return ""
	}
	return c.Value
}

// ensureCart returns the current cart ID, creating a cart (and cookie) if needed.
func (a *App) ensureCart(w http.ResponseWriter, r *http.Request) (string, error) {
	if id := a.existingCartID(r); id != "" {
		return id, nil
	}
	id, err := a.store.CreateCart(r.Context())
	if err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name: cartCookie, Value: id, Path: "/",
		MaxAge: 60 * 60 * 24 * 30, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	return id, nil
}

func (a *App) currentCart(r *http.Request) (Cart, error) {
	id := a.existingCartID(r)
	if id == "" {
		return Cart{}, nil
	}
	return a.store.GetCart(r.Context(), id)
}

type homeData struct {
	Cart       Cart
	Categories []categoryGroup
	Flash      string
}

type categoryGroup struct {
	Name     string
	Products []Product
}

func (a *App) Home(w http.ResponseWriter, r *http.Request) {
	products, err := a.products.ListProducts(r.Context())
	if err != nil {
		serverError(w, err)
		return
	}
	cart, err := a.currentCart(r)
	if err != nil {
		serverError(w, err)
		return
	}
	var groups []categoryGroup
	for _, p := range products {
		if len(groups) == 0 || groups[len(groups)-1].Name != p.Category {
			groups = append(groups, categoryGroup{Name: p.Category})
		}
		groups[len(groups)-1].Products = append(groups[len(groups)-1].Products, p)
	}
	flash := ""
	if added := r.URL.Query().Get("added"); added != "" {
		flash = "Added " + added + " to your cart."
	}
	a.render(w, http.StatusOK, "home", homeData{Cart: cart, Categories: groups, Flash: flash})
}

func (a *App) AddToCart(w http.ResponseWriter, r *http.Request) {
	productID, err := strconv.Atoi(r.FormValue("product_id"))
	if err != nil {
		http.Error(w, "bad product", http.StatusBadRequest)
		return
	}
	qty, err := strconv.Atoi(r.FormValue("quantity"))
	if err != nil || qty < 1 {
		qty = 1
	}
	if qty > 99 {
		qty = 99
	}
	cartID, err := a.ensureCart(w, r)
	if err != nil {
		serverError(w, err)
		return
	}
	name, err := a.store.AddToCart(r.Context(), cartID, productID, qty)
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "product not found", http.StatusNotFound)
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	cartAdds.Inc()
	http.Redirect(w, r, "/?added="+urlQueryEscape(name)+"#p"+strconv.Itoa(productID), http.StatusSeeOther)
}

func (a *App) UpdateCart(w http.ResponseWriter, r *http.Request) {
	cartID := a.existingCartID(r)
	if cartID == "" {
		http.Redirect(w, r, "/checkout", http.StatusSeeOther)
		return
	}
	productID, err := strconv.Atoi(r.FormValue("product_id"))
	if err != nil {
		http.Error(w, "bad product", http.StatusBadRequest)
		return
	}
	qty, err := strconv.Atoi(r.FormValue("quantity"))
	if err != nil {
		http.Error(w, "bad quantity", http.StatusBadRequest)
		return
	}
	if qty > 99 {
		qty = 99
	}
	if err := a.store.SetCartQuantity(r.Context(), cartID, productID, qty); err != nil {
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/checkout", http.StatusSeeOther)
}

type checkoutData struct {
	Cart  Cart
	Order *Order
	Error string
	Form  CheckoutInput
}

func (a *App) CheckoutPage(w http.ResponseWriter, r *http.Request) {
	cart, err := a.currentCart(r)
	if err != nil {
		serverError(w, err)
		return
	}
	data := checkoutData{Cart: cart}

	// Order confirmation view: only shown to the cart that placed the order.
	if s := r.URL.Query().Get("order"); s != "" {
		id, err := strconv.ParseInt(s, 10, 64)
		if err == nil {
			o, err := a.store.GetOrder(r.Context(), id)
			if err == nil && cart.ID != "" && o.CartID == cart.ID {
				data.Order = &o
			} else if err != nil && !errors.Is(err, ErrNotFound) {
				serverError(w, err)
				return
			}
		}
	}
	a.render(w, http.StatusOK, "checkout", data)
}

func (a *App) PlaceOrder(w http.ResponseWriter, r *http.Request) {
	in := CheckoutInput{
		Name:    strings.TrimSpace(r.FormValue("name")),
		Email:   strings.TrimSpace(r.FormValue("email")),
		Address: strings.TrimSpace(r.FormValue("address")),
	}
	cart, err := a.currentCart(r)
	if err != nil {
		serverError(w, err)
		return
	}
	fail := func(status int, msg string) {
		// Re-read the cart so the page reflects current stock.
		if cart.ID != "" {
			if c, err := a.store.GetCart(r.Context(), cart.ID); err == nil {
				cart = c
			}
		}
		a.render(w, status, "checkout", checkoutData{Cart: cart, Error: msg, Form: in})
	}

	switch {
	case in.Name == "" || in.Address == "":
		checkoutFailures.WithLabelValues("invalid_input").Inc()
		fail(http.StatusBadRequest, "Please enter your name and shipping address.")
		return
	case !validEmail(in.Email):
		checkoutFailures.WithLabelValues("invalid_input").Inc()
		fail(http.StatusBadRequest, "Please enter a valid email address.")
		return
	case cart.ID == "":
		checkoutFailures.WithLabelValues("empty_cart").Inc()
		fail(http.StatusBadRequest, ErrEmptyCart.Error())
		return
	}

	orderID, err := a.store.Checkout(r.Context(), cart.ID, in)
	var stockErr *StockError
	switch {
	case errors.Is(err, ErrEmptyCart):
		checkoutFailures.WithLabelValues("empty_cart").Inc()
		fail(http.StatusBadRequest, "Your cart is empty.")
		return
	case errors.As(err, &stockErr):
		checkoutFailures.WithLabelValues("out_of_stock").Inc()
		fail(http.StatusConflict, stockErr.Error())
		return
	case err != nil:
		checkoutFailures.WithLabelValues("error").Inc()
		serverError(w, err)
		return
	}
	ordersPlaced.Inc()
	orderRevenue.Add(float64(cart.TotalCents()) / 100)
	slog.Info("order placed", "order_id", orderID, "cart_id", cart.ID)
	http.Redirect(w, r, "/checkout?order="+strconv.FormatInt(orderID, 10), http.StatusSeeOther)
}

func validEmail(s string) bool {
	addr, err := mail.ParseAddress(s)
	return err == nil && addr.Address == s
}

func urlQueryEscape(s string) string {
	return template.URLQueryEscaper(s)
}
