package demo.app;

import static org.junit.jupiter.api.Assertions.assertEquals;
import org.junit.jupiter.api.Test;

class AppTest {
    @Test void greetsByName() { assertEquals("hello bob 2", App.greet("bob")); }
}
