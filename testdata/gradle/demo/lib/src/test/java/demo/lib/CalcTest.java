package demo.lib;

import static org.junit.jupiter.api.Assertions.assertEquals;
import org.junit.jupiter.api.Test;

class CalcTest {
    @Test void addsTwoNumbers() { assertEquals(5, Calc.add(2, 3)); }
    @Test void addsNegatives() { assertEquals(-3, Calc.add(-1, -2)); }
}
